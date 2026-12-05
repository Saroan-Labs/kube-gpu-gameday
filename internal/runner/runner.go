// Package runner runs a game day: baseline, inject, time every check, clear
// the fault (when the injector can), time the recovery checks, and build the
// scorecard.
package runner

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/saroan-labs/kube-gpu-gameday/internal/inject"
	"github.com/saroan-labs/kube-gpu-gameday/internal/kube"
	"github.com/saroan-labs/kube-gpu-gameday/internal/probe"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scenario"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scorecard"
)

// Options configure one run.
type Options struct {
	Scenario     *scenario.Scenario
	Cluster      kube.Cluster
	Injector     inject.Injector
	Env          probe.Env // Cluster/Node/Workload are filled in by the runner
	SkipBaseline bool
	Log          io.Writer
	Version      string
}

// Run executes the scenario. Baseline problems abort before any fault is
// injected and return a card with Result "aborted" (and no error).
func Run(ctx context.Context, o Options) (*scorecard.Card, error) {
	s := o.Scenario
	if o.Log == nil {
		o.Log = io.Discard
	}
	env := o.Env
	env.Cluster, env.Node, env.Workload = o.Cluster, s.Target.Node, s.Workload

	card := &scorecard.Card{
		Tool: "kube-gpu-gameday", Version: o.Version, Scenario: s.Name, Description: s.Description,
		Context: o.Cluster.Context(), Node: s.Target.Node, GPU: s.Target.GPU,
		Backend: o.Injector.Name(), Injection: o.Injector.Plan(), StartedAt: time.Now(),
	}
	defer func() { card.FinishedAt = time.Now() }()

	faultProbes, err := build(s.Checks, env)
	if err != nil {
		return nil, err
	}
	revertProbes, err := build(s.AfterRevert, env)
	if err != nil {
		return nil, err
	}

	if err := o.Injector.Prepare(ctx); err != nil {
		return nil, fmt.Errorf("prepare %s injector: %w", o.Injector.Name(), err)
	}

	// Baselines always run: they also record pre-fault reference values
	// (e.g. allocatable GPUs). Problems abort the run unless baselines are off.
	fmt.Fprintln(o.Log, "baseline: checking the platform is healthy before the fault…")
	var problems []string
	// An optional check whose baseline fails (say, Alertmanager not
	// port-forwarded) is skipped instead of blocking the run.
	preSkip := map[string]string{}
	baseline := func(list []scenario.Check, probes []probe.Probe) {
		for i, p := range probes {
			err := p.Baseline(ctx)
			switch {
			case err == nil:
			case !list[i].IsRequired():
				preSkip[list[i].Name] = "baseline: " + err.Error()
				card.Notes = append(card.Notes, fmt.Sprintf("Optional check %s skipped: %v", list[i].Name, err))
			default:
				problems = append(problems, fmt.Sprintf("%s: %v", list[i].Name, err))
			}
		}
	}
	baseline(s.Checks, faultProbes)
	baseline(s.AfterRevert, revertProbes)
	enforce := (s.Baseline == nil || *s.Baseline) && !o.SkipBaseline
	if len(problems) > 0 && enforce {
		card.Result = "aborted"
		card.Notes = append([]string{"Baseline failed, so no fault was injected. Fix these or rerun with --skip-baseline:"}, problems...)
		for _, c := range s.Checks {
			card.Checks = append(card.Checks, row(c, "fault", scorecard.Skipped, 0, "not run: baseline failed"))
		}
		return card, nil
	}
	if len(problems) > 0 {
		card.Notes = append(card.Notes, "Baseline problems ignored (--skip-baseline): "+strings.Join(problems, "; "))
	}

	fmt.Fprintf(o.Log, "inject: %s on node %s, GPU %s\n", o.Injector.Name(), s.Target.Node, s.Target.GPU)
	if err := o.Injector.Inject(ctx); err != nil {
		return nil, fmt.Errorf("inject: %w", err)
	}
	t0 := time.Now()
	card.InjectedAt = t0

	reverted := false
	canRevert := s.RevertEnabled() && o.Injector.CanRevert()
	defer func() {
		// Never leave a mock fault behind, even on error or Ctrl-C.
		if canRevert && !reverted {
			rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := o.Injector.Revert(rctx); err != nil {
				fmt.Fprintf(o.Log, "WARNING: could not clear the fault: %v\n", err)
			} else {
				fmt.Fprintln(o.Log, "fault cleared")
			}
		}
	}()

	card.Checks = append(card.Checks, phase(ctx, o.Log, "fault", s.Checks, faultProbes, t0, s.Settings.PollInterval.D(), preSkip)...)

	switch {
	case canRevert:
		fmt.Fprintln(o.Log, "revert: clearing the fault")
		if err := o.Injector.Revert(ctx); err != nil {
			card.Notes = append(card.Notes, "Could not clear the fault: "+err.Error())
			for _, c := range s.AfterRevert {
				card.Checks = append(card.Checks, row(c, "revert", scorecard.Skipped, 0, "fault could not be cleared"))
			}
			break
		}
		reverted = true
		t1 := time.Now()
		card.RevertedAt = t1
		card.Checks = append(card.Checks, phase(ctx, o.Log, "revert", s.AfterRevert, revertProbes, t1, s.Settings.PollInterval.D(), preSkip)...)
	case s.Inject.Backend == "dcgmi":
		card.Notes = append(card.Notes, "The injected DCGM value persists: replace node "+s.Target.Node+" (or let auto-repair do it) before reusing it.")
	case s.Inject.Backend == "mokka":
		card.Notes = append(card.Notes, "revert: false, so the mock fault is still active on "+s.Target.Node+". Clear it with: nvml-mock-ctl fail --gpu "+s.Target.GPU+" --mode healthy (or nvml-mock-ctl reset).")
	}
	card.Finalize()
	return card, nil
}

func build(checks []scenario.Check, env probe.Env) ([]probe.Probe, error) {
	out := make([]probe.Probe, len(checks))
	for i, c := range checks {
		p, err := probe.New(c, env)
		if err != nil {
			return nil, fmt.Errorf("check %s: %w", c.Name, err)
		}
		out[i] = p
	}
	return out, nil
}

func row(c scenario.Check, ph string, st scorecard.Status, elapsed time.Duration, detail string) scorecard.Check {
	hint := c.Hint
	if hint == "" {
		hint = scorecard.DefaultHint(c.Type)
	}
	return scorecard.Check{
		Name: c.Name, Type: c.Type, Phase: ph, Required: c.IsRequired(), Status: st,
		Seconds: round(elapsed), Target: round(c.Target.D()), Timeout: round(c.Timeout.D()),
		Detail: detail, Hint: hint,
	}
}

func round(d time.Duration) float64 {
	return float64(d.Milliseconds()/10) / 100
}

type state struct {
	status  scorecard.Status // "" while pending
	elapsed time.Duration
	detail  string
}

func satisfied(s scorecard.Status) bool { return s == scorecard.Pass || s == scorecard.Late }

// phase polls every check until each one is done, violated or timed out.
func phase(ctx context.Context, log io.Writer, name string, checks []scenario.Check, probes []probe.Probe, t0 time.Time, interval time.Duration, preSkip map[string]string) []scorecard.Check {
	if len(checks) == 0 {
		return nil
	}
	idx := map[string]int{}
	for i, c := range checks {
		idx[c.Name] = i
	}
	st := make([]state, len(checks))
	pending := len(checks)
	for i, c := range checks {
		if why, ok := preSkip[c.Name]; ok {
			st[i] = state{status: scorecard.Skipped, detail: why}
			pending--
		}
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()

	for pending > 0 {
		now := time.Now()
		elapsed := now.Sub(t0)
		var due []int
		for i, c := range checks {
			if st[i].status != "" {
				continue
			}
			if c.After != "" {
				dep := st[idx[c.After]]
				if dep.status == "" {
					if elapsed > c.Timeout.D() {
						st[i] = state{status: scorecard.Timeout, elapsed: elapsed, detail: "still waiting for " + c.After}
						pending--
						logRow(log, name, c, st[i])
					}
					continue
				}
				if !satisfied(dep.status) {
					st[i] = state{status: scorecard.Skipped, detail: c.After + " did not pass"}
					pending--
					logRow(log, name, c, st[i])
					continue
				}
			}
			if elapsed > c.Timeout.D() {
				st[i] = state{status: scorecard.Timeout, elapsed: elapsed, detail: st[i].detail}
				pending--
				logRow(log, name, c, st[i])
				continue
			}
			due = append(due, i)
		}

		results := make([]probe.Result, len(checks))
		var wg sync.WaitGroup
		for _, i := range due {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i] = probes[i].Poll(ctx, t0)
			}(i)
		}
		wg.Wait()

		for _, i := range due {
			r, c := results[i], checks[i]
			switch {
			case r.Violation != "":
				st[i] = state{status: scorecard.Violated, elapsed: elapsed, detail: r.Violation}
			case r.Done:
				s := scorecard.Pass
				if c.Target > 0 && elapsed > c.Target.D() {
					s = scorecard.Late
				}
				st[i] = state{status: s, elapsed: elapsed, detail: r.Detail}
			default:
				st[i].detail = r.Detail
				continue
			}
			pending--
			logRow(log, name, c, st[i])
		}
		if pending == 0 {
			break
		}
		select {
		case <-ctx.Done():
			for i, c := range checks {
				if st[i].status == "" {
					st[i] = state{status: scorecard.Errored, elapsed: time.Since(t0), detail: "interrupted: " + ctx.Err().Error()}
					logRow(log, name, c, st[i])
				}
			}
			pending = 0
		case <-tick.C:
		}
	}

	out := make([]scorecard.Check, len(checks))
	for i, c := range checks {
		el := st[i].elapsed
		if !satisfied(st[i].status) && st[i].status != scorecard.Violated {
			el = 0 // a time only means something when the step happened
		}
		out[i] = row(c, name, st[i].status, el, st[i].detail)
	}
	return out
}

func logRow(w io.Writer, ph string, c scenario.Check, s state) {
	d := s.detail
	if len(d) > 100 {
		d = d[:97] + "..."
	}
	fmt.Fprintf(w, "[%s %6.1fs] %-14s %-8s %s\n", ph, s.elapsed.Seconds(), c.Name, strings.ToUpper(string(s.status)), d)
}
