// Package inject triggers a GPU fault through an existing injector. This tool
// does not fake GPUs or faults itself: NVIDIA Mokka (nvml-mock-ctl) and DCGM
// (dcgmi) do the breaking; a human can too.
package inject

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/saroan-labs/kube-gpu-gameday/internal/kube"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scenario"
)

// Injector starts (and, if it can, undoes) a fault on the target node.
type Injector interface {
	Name() string
	// Plan describes what Inject will do, for dry runs and the scorecard.
	Plan() []string
	// Prepare resolves targets and checks safety rails; no fault yet.
	Prepare(ctx context.Context) error
	Inject(ctx context.Context) error
	// CanRevert reports whether Revert undoes the fault.
	CanRevert() bool
	Revert(ctx context.Context) error
}

// Options carries run-time switches the scenario file must not set itself.
type Options struct {
	// AllowIrreversible is the --i-understand-this-is-irreversible flag.
	AllowIrreversible bool
	// In and Out are the terminal for the manual backend.
	In  io.Reader
	Out io.Writer
}

// ErrIrreversible is returned when dcgmi is used without the explicit flag.
var ErrIrreversible = errors.New("backend dcgmi injects a fault DCGM cannot clear (the node must be replaced afterwards); rerun with --i-understand-this-is-irreversible")

// New builds the injector for a scenario.
func New(s *scenario.Scenario, c kube.Cluster, opt Options) (Injector, error) {
	switch s.Inject.Backend {
	case "mokka":
		return &Mokka{cfg: *s.Inject.Mokka, node: s.Target.Node, gpu: s.Target.GPU, c: c}, nil
	case "dcgmi":
		if !opt.AllowIrreversible {
			return nil, ErrIrreversible
		}
		return &DCGMI{cfg: *s.Inject.DCGMI, node: s.Target.Node, c: c}, nil
	case "manual":
		m := &Manual{node: s.Target.Node, in: opt.In, out: opt.Out}
		if s.Inject.Manual != nil {
			m.instructions = s.Inject.Manual.Instructions
		}
		return m, nil
	}
	return nil, fmt.Errorf("unknown backend %q", s.Inject.Backend)
}

// Mokka drives nvml-mock-ctl in the nvml-mock DaemonSet pod on the node.
// nvml-mock-ctl is per-node: it only changes the node whose pod runs it.
type Mokka struct {
	cfg  scenario.MokkaInject
	node string
	gpu  string
	c    kube.Cluster
	pod  string
}

// Name implements Injector.
func (m *Mokka) Name() string { return "mokka" }

// InjectCmd is the nvml-mock-ctl command for the fault.
func (m *Mokka) InjectCmd() []string {
	if m.cfg.Command == "temp" {
		return []string{"nvml-mock-ctl", "temp", "--gpu", m.gpu, strconv.Itoa(m.cfg.TempC)}
	}
	cmd := []string{"nvml-mock-ctl", "fail", "--gpu", m.gpu, "--mode", m.cfg.Mode}
	if m.cfg.AfterCalls > 0 {
		cmd = append(cmd, "--after-calls", strconv.Itoa(m.cfg.AfterCalls))
	}
	if m.cfg.XID > 0 {
		cmd = append(cmd, "--xid", strconv.Itoa(m.cfg.XID))
	}
	return cmd
}

// RevertCmd returns the device to its pristine profile. For "fail" this is
// --mode healthy; for "temp" it is reset (pinned metrics are overrides too).
func (m *Mokka) RevertCmd() []string {
	if m.cfg.Command == "temp" {
		return []string{"nvml-mock-ctl", "reset", "--gpu", m.gpu}
	}
	return []string{"nvml-mock-ctl", "fail", "--gpu", m.gpu, "--mode", "healthy"}
}

func (m *Mokka) podName() string {
	if m.pod != "" {
		return m.pod
	}
	return "<nvml-mock pod on " + m.node + ">"
}

// Plan implements Injector.
func (m *Mokka) Plan() []string {
	ctxName := "<context>"
	if m.c != nil {
		ctxName = m.c.Context()
	}
	p := []string{
		fmt.Sprintf("find pod: kubectl --context %s -n %s get pod -l %s --field-selector spec.nodeName=%s", ctxName, m.cfg.Namespace, m.cfg.PodSelector, m.node),
		"inject: kubectl " + strings.Join(kube.ExecArgs(ctxName, "", m.cfg.Namespace, m.podName(), m.cfg.Container, m.InjectCmd()), " "),
	}
	if m.CanRevert() {
		p = append(p, "revert: kubectl "+strings.Join(kube.ExecArgs(ctxName, "", m.cfg.Namespace, m.podName(), m.cfg.Container, m.RevertCmd()), " "))
	}
	if m.cfg.XID > 0 {
		p = append(p, "note: the Xid reaches the kernel log only if Mokka runs with nodeAgent.kernelLog.enabled=true; kernel logs never retract an Xid")
	}
	return p
}

// Prepare finds the nvml-mock pod on the target node.
func (m *Mokka) Prepare(ctx context.Context) error {
	pods, err := m.c.ListPods(ctx, m.cfg.Namespace, m.cfg.PodSelector, m.node)
	if err != nil {
		return fmt.Errorf("find nvml-mock pod: %w", err)
	}
	for _, p := range pods {
		if p.Phase == "Running" && !p.Deleting {
			m.pod = p.Name
			return nil
		}
	}
	return fmt.Errorf("no running pod matching %q in namespace %s on node %s: is Mokka (nvml-mock) installed there?", m.cfg.PodSelector, m.cfg.Namespace, m.node)
}

// Inject implements Injector.
func (m *Mokka) Inject(ctx context.Context) error {
	if m.pod == "" {
		return errors.New("mokka: Prepare not called")
	}
	if out, err := m.c.Exec(ctx, m.cfg.Namespace, m.pod, m.cfg.Container, m.InjectCmd()); err != nil {
		return fmt.Errorf("nvml-mock-ctl: %w %s", err, strings.TrimSpace(out))
	}
	return nil
}

// CanRevert implements Injector.
func (m *Mokka) CanRevert() bool { return m.cfg.Revert == nil || *m.cfg.Revert }

// Revert implements Injector.
func (m *Mokka) Revert(ctx context.Context) error {
	if out, err := m.c.Exec(ctx, m.cfg.Namespace, m.pod, m.cfg.Container, m.RevertCmd()); err != nil {
		return fmt.Errorf("nvml-mock-ctl revert: %w %s", err, strings.TrimSpace(out))
	}
	return nil
}

// DCGMI runs `dcgmi test --inject` in a pod on a real GPU node. The injected
// value persists in DCGM; there is no revert.
type DCGMI struct {
	cfg  scenario.DCGMIInject
	node string
	c    kube.Cluster
}

// Name implements Injector.
func (d *DCGMI) Name() string { return "dcgmi" }

// InjectCmd is the dcgmi command. dcgmi talks to localhost:5555 by default;
// note that in dcgmi "-h" means help, not host.
func (d *DCGMI) InjectCmd() []string {
	return []string{"dcgmi", "test", "--inject", "--gpuid", strconv.Itoa(d.cfg.GPUID), "-f", strconv.Itoa(d.cfg.FieldID), "-v", strconv.Itoa(d.cfg.XID)}
}

// Plan implements Injector.
func (d *DCGMI) Plan() []string {
	ctxName := "<context>"
	if d.c != nil {
		ctxName = d.c.Context()
	}
	return []string{
		fmt.Sprintf("safety: node %s must carry label %s, and pod %s/%s must run on it", d.node, d.cfg.AllowLabel, d.cfg.Namespace, d.cfg.Pod),
		"inject: kubectl " + strings.Join(kube.ExecArgs(ctxName, "", d.cfg.Namespace, d.cfg.Pod, d.cfg.Container, d.InjectCmd()), " "),
		"IRREVERSIBLE: the injected Xid stays in DCGM until the node is replaced",
	}
}

// Prepare enforces the opt-in label and that the pod is on the target node.
func (d *DCGMI) Prepare(ctx context.Context) error {
	n, err := d.c.GetNode(ctx, d.node)
	if err != nil {
		return err
	}
	k, v, _ := strings.Cut(d.cfg.AllowLabel, "=")
	if n.Labels[k] != v {
		return fmt.Errorf("refusing: node %s does not carry the opt-in label %s=%s (label the node yourself if it is safe to recycle)", d.node, k, v)
	}
	pods, err := d.c.ListPods(ctx, d.cfg.Namespace, "", d.node)
	if err != nil {
		return err
	}
	for _, p := range pods {
		if p.Name == d.cfg.Pod {
			if p.Phase != "Running" {
				return fmt.Errorf("pod %s/%s is %s, not Running", d.cfg.Namespace, d.cfg.Pod, p.Phase)
			}
			return nil
		}
	}
	return fmt.Errorf("refusing: pod %s/%s is not running on node %s", d.cfg.Namespace, d.cfg.Pod, d.node)
}

// Inject implements Injector.
func (d *DCGMI) Inject(ctx context.Context) error {
	out, err := d.c.Exec(ctx, d.cfg.Namespace, d.cfg.Pod, d.cfg.Container, d.InjectCmd())
	if err != nil {
		return fmt.Errorf("dcgmi: %w %s", err, strings.TrimSpace(out))
	}
	// dcgmi prints "Successfully injected field info." on success.
	if !strings.Contains(strings.ToLower(out), "success") {
		return fmt.Errorf("dcgmi did not report success: %s", strings.TrimSpace(out))
	}
	return nil
}

// CanRevert implements Injector.
func (d *DCGMI) CanRevert() bool { return false }

// Revert implements Injector.
func (d *DCGMI) Revert(context.Context) error {
	return errors.New("dcgmi injections cannot be reverted")
}

// Manual waits for a person to inject the fault, then starts the stopwatch.
type Manual struct {
	node         string
	instructions string
	in           io.Reader
	out          io.Writer
}

// Name implements Injector.
func (m *Manual) Name() string { return "manual" }

// Plan implements Injector.
func (m *Manual) Plan() []string {
	p := []string{"operator injects the fault on node " + m.node + ", then presses Enter to start the stopwatch"}
	if m.instructions != "" {
		p = append(p, "instructions: "+m.instructions)
	}
	return p
}

// Prepare implements Injector.
func (m *Manual) Prepare(context.Context) error {
	if m.in == nil || m.out == nil {
		return errors.New("manual backend needs a terminal")
	}
	return nil
}

// Inject blocks until the operator presses Enter.
func (m *Manual) Inject(ctx context.Context) error {
	if m.instructions != "" {
		fmt.Fprintf(m.out, "\n%s\n", m.instructions)
	}
	fmt.Fprintf(m.out, "Inject the fault on node %s now, then press Enter to start the stopwatch: ", m.node)
	done := make(chan error, 1)
	go func() {
		_, err := bufio.NewReader(m.in).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		done <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// CanRevert implements Injector.
func (m *Manual) CanRevert() bool { return false }

// Revert implements Injector.
func (m *Manual) Revert(context.Context) error {
	return errors.New("manual faults are reverted by the operator")
}
