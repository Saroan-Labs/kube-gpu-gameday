// Package probe implements the timed checks of a game day. Each probe is
// polled until it is satisfied; the runner records when that happened.
package probe

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/saroan-labs/kube-gpu-gameday/internal/kube"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scenario"
)

// Result of one poll.
type Result struct {
	Done      bool   // the check is satisfied
	Violation string // a hard failure seen during the wait (ends the check)
	Detail    string // what was observed, for the scorecard
}

// Probe is one check.
type Probe interface {
	// Baseline runs before the fault: it records reference values and returns
	// an error if the check would be meaningless (e.g. node already cordoned).
	Baseline(ctx context.Context) error
	// Poll is called repeatedly after t0 (the injection or revert time).
	Poll(ctx context.Context, t0 time.Time) Result
}

// Env is what probes share.
type Env struct {
	Cluster  kube.Cluster
	Node     string
	Workload *scenario.Workload
	HTTP     *http.Client
	// RunCommand runs a local command (swappable for tests).
	RunCommand func(ctx context.Context, argv []string, env []string) error
}

// New builds the probe for a check.
func New(c scenario.Check, env Env) (Probe, error) {
	if env.HTTP == nil {
		env.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	if env.RunCommand == nil {
		env.RunCommand = runLocal
	}
	switch c.Type {
	case scenario.CheckDetected:
		return &signalProbe{env: env, sig: *c.Signals, want: true}, nil
	case scenario.CheckCleared:
		return &signalProbe{env: env, sig: *c.Signals, want: false}, nil
	case scenario.CheckCordoned:
		return &cordonProbe{env: env, want: true}, nil
	case scenario.CheckUncordoned:
		return &cordonProbe{env: env, want: false}, nil
	case scenario.CheckDrained:
		return &drainProbe{env: env}, nil
	case scenario.CheckRescheduled:
		return &rescheduleProbe{env: env}, nil
	case scenario.CheckAlert:
		return &alertProbe{env: env, c: c}, nil
	case scenario.CheckHTTP:
		return &httpProbe{env: env, c: c}, nil
	case scenario.CheckCommand:
		return &commandProbe{env: env, argv: c.Command}, nil
	case scenario.CheckLog:
		re, err := regexp.Compile(c.Pattern)
		if err != nil {
			return nil, err
		}
		return &logProbe{env: env, c: c, re: re}, nil
	}
	return nil, fmt.Errorf("unknown check type %q", c.Type)
}

// signalProbe: any configured fault signal present on the node (or, for
// "cleared", none present).
type signalProbe struct {
	env      Env
	sig      scenario.Signals
	want     bool
	baseline int64 // allocatable count before the fault; -1 if unknown
}

func (p *signalProbe) Baseline(ctx context.Context) error {
	n, err := p.env.Cluster.GetNode(ctx, p.env.Node)
	if err != nil {
		return err
	}
	p.baseline = allocatable(n, p.sig.AllocatableDrop)
	if p.want {
		if found := p.present(n); len(found) > 0 {
			return fmt.Errorf("fault signals already present before injection: %s", strings.Join(found, ", "))
		}
	}
	return nil
}

func allocatable(n kube.Node, res string) int64 {
	if res == "" {
		return -1
	}
	v, err := strconv.ParseInt(n.Allocatable[res], 10, 64)
	if err != nil {
		return -1
	}
	return v
}

func (p *signalProbe) present(n kube.Node) []string {
	var found []string
	for _, t := range p.sig.ConditionsTrue {
		if c, ok := n.Condition(t); ok && c.Status == "True" {
			found = append(found, "condition "+t+"=True"+msg(c))
		}
	}
	for _, t := range p.sig.ConditionsFalse {
		if c, ok := n.Condition(t); ok && c.Status == "False" {
			found = append(found, "condition "+t+"=False"+msg(c))
		}
	}
	for _, k := range p.sig.Taints {
		if n.HasTaint(k) {
			found = append(found, "taint "+k)
		}
	}
	for _, l := range p.sig.Labels {
		k, v, hasV := strings.Cut(l, "=")
		got, ok := n.Labels[k]
		if ok && (!hasV || got == v) {
			found = append(found, "label "+k+"="+got)
		}
	}
	if p.baseline >= 0 {
		if now := allocatable(n, p.sig.AllocatableDrop); now >= 0 && now < p.baseline {
			found = append(found, fmt.Sprintf("allocatable %s %d→%d", p.sig.AllocatableDrop, p.baseline, now))
		}
	}
	return found
}

func msg(c kube.Condition) string {
	if c.Message == "" {
		return ""
	}
	m := c.Message
	if len(m) > 80 {
		m = m[:77] + "..."
	}
	return " (" + m + ")"
}

func (p *signalProbe) Poll(ctx context.Context, _ time.Time) Result {
	n, err := p.env.Cluster.GetNode(ctx, p.env.Node)
	if err != nil {
		return Result{Detail: err.Error()}
	}
	found := p.present(n)
	if p.want && len(found) > 0 {
		return Result{Done: true, Detail: strings.Join(found, "; ")}
	}
	if !p.want && len(found) == 0 {
		return Result{Done: true, Detail: "no fault signals left on the node"}
	}
	if p.want {
		return Result{Detail: "no fault signal on the node yet"}
	}
	return Result{Detail: "still present: " + strings.Join(found, "; ")}
}

// cordonProbe: node unschedulable (or schedulable again).
type cordonProbe struct {
	env  Env
	want bool
}

func (p *cordonProbe) Baseline(ctx context.Context) error {
	n, err := p.env.Cluster.GetNode(ctx, p.env.Node)
	if err != nil {
		return err
	}
	if p.want && n.Unschedulable {
		return fmt.Errorf("node %s is already cordoned", p.env.Node)
	}
	return nil
}

func (p *cordonProbe) Poll(ctx context.Context, _ time.Time) Result {
	n, err := p.env.Cluster.GetNode(ctx, p.env.Node)
	if err != nil {
		return Result{Detail: err.Error()}
	}
	if n.Unschedulable == p.want {
		if p.want {
			by := n.Labels["k8saas.nvidia.com/cordon-by"]
			if by != "" {
				return Result{Done: true, Detail: "cordoned by " + by}
			}
			return Result{Done: true, Detail: "node unschedulable"}
		}
		return Result{Done: true, Detail: "node schedulable again"}
	}
	if p.want {
		return Result{Detail: "node still schedulable"}
	}
	return Result{Detail: "node still cordoned"}
}

// drainProbe: no workload pods left holding the faulted node.
type drainProbe struct{ env Env }

func (p *drainProbe) Baseline(ctx context.Context) error {
	pods, err := p.env.Cluster.ListPods(ctx, p.env.Workload.Namespace, p.env.Workload.Selector, p.env.Node)
	if err != nil {
		return err
	}
	if len(live(pods)) == 0 {
		return fmt.Errorf("no workload pods (%s) on node %s before the fault, so a drain cannot be observed", p.env.Workload.Selector, p.env.Node)
	}
	return nil
}

func live(pods []kube.Pod) []kube.Pod {
	var out []kube.Pod
	for _, p := range pods {
		if !p.Terminated() {
			out = append(out, p)
		}
	}
	return out
}

func (p *drainProbe) Poll(ctx context.Context, _ time.Time) Result {
	pods, err := p.env.Cluster.ListPods(ctx, p.env.Workload.Namespace, p.env.Workload.Selector, p.env.Node)
	if err != nil {
		return Result{Detail: err.Error()}
	}
	if l := live(pods); len(l) > 0 {
		return Result{Detail: fmt.Sprintf("%d workload pod(s) still on the node", len(l))}
	}
	return Result{Done: true, Detail: "no workload pods left on the node"}
}

// rescheduleProbe: enough Ready workload pods on other nodes, and no new
// workload pod placed on the faulted node after the fault.
type rescheduleProbe struct{ env Env }

func (p *rescheduleProbe) Baseline(ctx context.Context) error {
	pods, err := p.env.Cluster.ListPods(ctx, p.env.Workload.Namespace, p.env.Workload.Selector, "")
	if err != nil {
		return err
	}
	ready, onNode := 0, 0
	for _, pod := range pods {
		if pod.Ready {
			ready++
		}
		if pod.NodeName == p.env.Node && !pod.Terminated() {
			onNode++
		}
	}
	if onNode == 0 {
		return fmt.Errorf("no workload pods (%s) on node %s before the fault, so nothing has to move", p.env.Workload.Selector, p.env.Node)
	}
	if ready < p.env.Workload.MinReady {
		return fmt.Errorf("workload has %d Ready pod(s) before the fault, want at least %d", ready, p.env.Workload.MinReady)
	}
	return nil
}

func (p *rescheduleProbe) Poll(ctx context.Context, t0 time.Time) Result {
	pods, err := p.env.Cluster.ListPods(ctx, p.env.Workload.Namespace, p.env.Workload.Selector, "")
	if err != nil {
		return Result{Detail: err.Error()}
	}
	ready := 0
	for _, pod := range pods {
		// Creation timestamps have 1s resolution; allow for it.
		if pod.NodeName == p.env.Node && !pod.Deleting && !pod.Terminated() && pod.Created.After(t0.Add(time.Second)) {
			return Result{Violation: fmt.Sprintf("new pod %s/%s was scheduled back onto the faulted node %s", pod.Namespace, pod.Name, p.env.Node)}
		}
		if pod.Ready && pod.NodeName != p.env.Node && !pod.Deleting {
			ready++
		}
	}
	if ready >= p.env.Workload.MinReady {
		return Result{Done: true, Detail: fmt.Sprintf("%d Ready pod(s) on healthy nodes", ready)}
	}
	return Result{Detail: fmt.Sprintf("%d/%d Ready pod(s) on healthy nodes", ready, p.env.Workload.MinReady)}
}

// commandProbe: a local command exits 0. GAMEDAY_NODE and GAMEDAY_T0 are set.
type commandProbe struct {
	env  Env
	argv []string
}

func (p *commandProbe) Baseline(context.Context) error { return nil }

func (p *commandProbe) Poll(ctx context.Context, t0 time.Time) Result {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	env := []string{"GAMEDAY_NODE=" + p.env.Node, "GAMEDAY_T0=" + t0.UTC().Format(time.RFC3339)}
	if err := p.env.RunCommand(cctx, p.argv, env); err != nil {
		return Result{Detail: "command: " + err.Error()}
	}
	return Result{Done: true, Detail: "command exited 0"}
}

func runLocal(ctx context.Context, argv []string, env []string) error {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Env = append(c.Environ(), env...)
	out, err := c.CombinedOutput()
	if err != nil {
		s := strings.TrimSpace(string(out))
		if len(s) > 200 {
			s = s[len(s)-200:]
		}
		return fmt.Errorf("%v %s", err, s)
	}
	return nil
}

// logProbe: a pattern appears in the logs of matching pods after t0
// (e.g. a training job logging "resumed from checkpoint").
type logProbe struct {
	env Env
	c   scenario.Check
	re  *regexp.Regexp
}

func (p *logProbe) Baseline(context.Context) error { return nil }

func (p *logProbe) Poll(ctx context.Context, t0 time.Time) Result {
	pods, err := p.env.Cluster.ListPods(ctx, p.c.Namespace, p.c.Selector, "")
	if err != nil {
		return Result{Detail: err.Error()}
	}
	for _, pod := range pods {
		if pod.Phase == "Pending" {
			continue
		}
		logs, err := p.env.Cluster.Logs(ctx, pod.Namespace, pod.Name, p.c.Container, t0)
		if err != nil {
			continue
		}
		if m := p.re.FindString(logs); m != "" {
			return Result{Done: true, Detail: fmt.Sprintf("%s/%s logged %q", pod.Namespace, pod.Name, m)}
		}
	}
	return Result{Detail: fmt.Sprintf("pattern not seen in %d pod(s)", len(pods))}
}
