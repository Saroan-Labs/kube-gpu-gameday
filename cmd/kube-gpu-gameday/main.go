// Command kube-gpu-gameday runs a GPU failure game day on Kubernetes: it triggers a
// fault through an existing injector (NVIDIA Mokka, DCGM, or a person), times
// detection, cordon, drain, reschedule, alerting and service recovery against
// targets, and writes a scorecard.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/saroan-labs/kube-gpu-gameday/internal/inject"
	"github.com/saroan-labs/kube-gpu-gameday/internal/kube"
	"github.com/saroan-labs/kube-gpu-gameday/internal/probe"
	"github.com/saroan-labs/kube-gpu-gameday/internal/runner"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scenario"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scorecard"
)

var (
	version = "dev"
	commit  = "none"
)

const usage = `kube-gpu-gameday: break a GPU node on purpose, time the recovery, score it.

Usage:
  kube-gpu-gameday validate -f SCENARIO.yaml
  kube-gpu-gameday run -f SCENARIO.yaml --dry-run
  kube-gpu-gameday run -f SCENARIO.yaml --context NAME [flags]
  kube-gpu-gameday report -f scorecard.json
  kube-gpu-gameday version

run flags:
  -f PATH                scenario file (required)
  --context NAME         kubeconfig context (required for live runs; the
                         current context is never used implicitly)
  --kubeconfig PATH      kubeconfig file (default: kubectl's default)
  --dry-run              print the plan and the exact injection commands; no cluster calls
  --yes                  skip the "type the context name" confirmation
  --skip-baseline        inject even if the pre-fault health checks fail
  --out DIR              where to write scorecard.json and scorecard.md
                         (default out/<scenario>-<time>)
  --i-understand-this-is-irreversible
                         required for the dcgmi backend: DCGM injections persist
                         until the node is replaced

Exit codes: 0 all required checks passed, 2 a required check failed,
3 aborted at baseline (no fault injected), 1 usage or runtime error.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	code, err := run(ctx, os.Args[1:], os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	os.Exit(code)
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) (int, error) {
	if len(args) == 0 {
		fmt.Fprint(out, usage)
		return 1, errors.New("no command given")
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(out, usage)
		return 0, nil
	case "version":
		fmt.Fprintf(out, "kube-gpu-gameday %s (%s), scenario format %s\n", version, commit, scenario.APIVersion)
		return 0, nil
	case "validate":
		return cmdValidate(args[1:], out)
	case "run":
		return cmdRun(ctx, args[1:], in, out)
	case "report":
		return cmdReport(args[1:], out)
	}
	return 1, fmt.Errorf("unknown command %q (try --help)", args[0])
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func cmdValidate(args []string, out io.Writer) (int, error) {
	fs := newFlags("validate")
	file := fs.String("f", "", "")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}
	if *file == "" {
		return 1, errors.New("validate: -f SCENARIO.yaml is required")
	}
	s, err := scenario.Load(*file)
	if err != nil {
		return 1, err
	}
	fmt.Fprintf(out, "%s: OK (%s backend, %d fault check(s), %d recovery check(s))\n", *file, s.Inject.Backend, len(s.Checks), len(s.AfterRevert))
	return 0, nil
}

func cmdReport(args []string, out io.Writer) (int, error) {
	fs := newFlags("report")
	file := fs.String("f", "", "")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}
	if *file == "" {
		return 1, errors.New("report: -f scorecard.json is required")
	}
	f, err := os.Open(*file)
	if err != nil {
		return 1, err
	}
	defer f.Close()
	card, err := scorecard.ReadJSON(f)
	if err != nil {
		return 1, err
	}
	return 0, card.WriteMarkdown(out)
}

func cmdRun(ctx context.Context, args []string, in io.Reader, out io.Writer) (int, error) {
	fs := newFlags("run")
	file := fs.String("f", "", "")
	kctx := fs.String("context", "", "")
	kubeconfig := fs.String("kubeconfig", "", "")
	dry := fs.Bool("dry-run", false, "")
	yes := fs.Bool("yes", false, "")
	skipBaseline := fs.Bool("skip-baseline", false, "")
	outDir := fs.String("out", "", "")
	irreversible := fs.Bool("i-understand-this-is-irreversible", false, "")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}
	if *file == "" {
		return 1, errors.New("run: -f SCENARIO.yaml is required")
	}
	s, err := scenario.Load(*file)
	if err != nil {
		return 1, err
	}

	if *dry {
		return printPlan(s, *kctx, *irreversible, out)
	}

	cluster, err := kube.NewKubectl(*kubeconfig, *kctx, nil)
	if err != nil {
		return 1, err
	}
	// One buffered reader for both the confirmation and the manual backend's
	// Enter, so neither swallows the other's input.
	br := bufio.NewReader(in)
	inj, err := inject.New(s, cluster, inject.Options{AllowIrreversible: *irreversible, In: br, Out: out})
	if err != nil {
		return 1, err
	}

	fmt.Fprintf(out, "Scenario %q: %s fault on node %s (GPU %s) in context %s\n", s.Name, inj.Name(), s.Target.Node, s.Target.GPU, cluster.Context())
	for _, l := range inj.Plan() {
		fmt.Fprintln(out, "  "+l)
	}
	if !*yes {
		fmt.Fprintf(out, "Type the context name (%s) to continue: ", cluster.Context())
		line, _ := br.ReadString('\n')
		if strings.TrimSpace(line) != cluster.Context() {
			return 1, errors.New("not confirmed; nothing was changed")
		}
	}

	card, err := runner.Run(ctx, runner.Options{
		Scenario: s, Cluster: cluster, Injector: inj, Env: probe.Env{},
		SkipBaseline: *skipBaseline, Log: out, Version: version,
	})
	if err != nil {
		return 1, err
	}

	dir := *outDir
	if dir == "" {
		dir = filepath.Join("out", fmt.Sprintf("%s-%s", safeName(s.Name), time.Now().UTC().Format("20060102T150405Z")))
	}
	if err := writeCard(card, dir); err != nil {
		return 1, err
	}
	fmt.Fprintln(out)
	if err := card.WriteMarkdown(out); err != nil {
		return 1, err
	}
	fmt.Fprintf(out, "\nScorecard written to %s\n", dir)
	switch card.Result {
	case "pass":
		return 0, nil
	case "aborted":
		return 3, nil
	}
	return 2, nil
}

func printPlan(s *scenario.Scenario, kctx string, irreversible bool, out io.Writer) (int, error) {
	name := kctx
	if name == "" {
		name = "<context>"
	}
	inj, err := inject.New(s, planCluster(name), inject.Options{AllowIrreversible: true, In: strings.NewReader(""), Out: io.Discard})
	if err != nil {
		return 1, err
	}
	fmt.Fprintf(out, "DRY RUN: scenario %q\n%s\n", s.Name, strings.TrimSpace(s.Description))
	fmt.Fprintf(out, "target: node %s, GPU %s\n\ninjection (%s):\n", s.Target.Node, s.Target.GPU, inj.Name())
	for _, l := range inj.Plan() {
		fmt.Fprintln(out, "  "+l)
	}
	if s.Inject.Backend == "dcgmi" && !irreversible {
		fmt.Fprintln(out, "  (a live run needs --i-understand-this-is-irreversible)")
	}
	fmt.Fprintln(out, "\nchecks, timed from the injection:")
	listChecks(out, s.Checks)
	if len(s.AfterRevert) > 0 {
		fmt.Fprintln(out, "\nafter clearing the fault, timed from the revert:")
		listChecks(out, s.AfterRevert)
	}
	fmt.Fprintf(out, "\npoll every %s; baseline checks %s\n", s.Settings.PollInterval.D(), map[bool]string{true: "on", false: "off"}[s.Baseline == nil || *s.Baseline])
	return 0, nil
}

func listChecks(out io.Writer, checks []scenario.Check) {
	for _, c := range checks {
		target := "no target"
		if c.Target > 0 {
			target = "target " + c.Target.D().String()
		}
		extra := ""
		if c.After != "" {
			extra = ", after " + c.After
		}
		if !c.IsRequired() {
			extra += ", optional"
		}
		fmt.Fprintf(out, "  - %-14s %-11s %s, timeout %s%s\n", c.Name, c.Type, target, c.Timeout.D(), extra)
	}
}

// planCluster is a Cluster that only knows its name; the dry run never calls it.
type planCluster string

func (p planCluster) Context() string { return string(p) }
func (planCluster) GetNode(context.Context, string) (kube.Node, error) {
	return kube.Node{}, errors.New("dry run")
}
func (planCluster) ListPods(context.Context, string, string, string) ([]kube.Pod, error) {
	return nil, errors.New("dry run")
}
func (planCluster) Exec(context.Context, string, string, string, []string) (string, error) {
	return "", errors.New("dry run")
}
func (planCluster) Logs(context.Context, string, string, string, time.Time) (string, error) {
	return "", errors.New("dry run")
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, s)
}

func writeCard(card *scorecard.Card, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	jf, err := os.Create(filepath.Join(dir, "scorecard.json"))
	if err != nil {
		return err
	}
	if err := card.WriteJSON(jf); err != nil {
		jf.Close()
		return err
	}
	if err := jf.Close(); err != nil {
		return err
	}
	mf, err := os.Create(filepath.Join(dir, "scorecard.md"))
	if err != nil {
		return err
	}
	if err := card.WriteMarkdown(mf); err != nil {
		mf.Close()
		return err
	}
	return mf.Close()
}
