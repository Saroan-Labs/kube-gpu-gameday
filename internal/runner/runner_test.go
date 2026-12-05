package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/saroan-labs/kube-gpu-gameday/internal/inject"
	"github.com/saroan-labs/kube-gpu-gameday/internal/kube"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scenario"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scorecard"
)

const scen = `
apiVersion: kube-gpu-gameday/v1
name: rehearsal
target: {node: w1, gpu: "0"}
workload: {namespace: ml, selector: app=x}
inject:
  backend: mokka
  mokka: {mode: ecc_uncorrectable, xid: 79}
checks:
  - {name: detected, type: detected, target: 2s, timeout: 3s}
  - {name: cordoned, type: cordoned, target: 2s, timeout: 3s}
  - {name: drained, type: drained, target: 2s, timeout: 3s, after: cordoned}
  - {name: rescheduled, type: rescheduled, target: 2s, timeout: 3s}
afterRevert:
  - {name: cleared, type: cleared, target: 2s, timeout: 3s}
  - {name: uncordoned, type: uncordoned, target: 2s, timeout: 3s}
settings: {pollInterval: 10ms}
`

// healthyPlatform simulates NVSentinel + a Deployment: the fault shows up as a
// node condition, then a cordon, then the pod moves; revert clears it all.
func healthyPlatform(t *testing.T, breakReschedule bool) *kube.Fake {
	t.Helper()
	f := kube.NewFake()
	f.Nodes["w1"] = kube.Node{Name: "w1", Allocatable: map[string]string{"nvidia.com/gpu": "8"}}
	f.AddPod(kube.Pod{Namespace: "mokka", Name: "nvml-mock-1", NodeName: "w1", Phase: "Running"}, map[string]string{"app.kubernetes.io/name": "nvml-mock"})
	f.AddPod(kube.Pod{Namespace: "ml", Name: "a", NodeName: "w1", Phase: "Running", Ready: true, Created: time.Now().Add(-time.Hour)}, map[string]string{"app": "x"})

	var injected, reverted time.Time
	f.OnExec = func(f *kube.Fake, cmd []string) (string, error) {
		if strings.Contains(strings.Join(cmd, " "), "--mode healthy") {
			reverted = time.Now()
		} else {
			injected = time.Now()
		}
		return "", nil
	}
	moved := false
	f.Tick = func(f *kube.Fake) {
		n := f.Nodes["w1"]
		if !injected.IsZero() && reverted.IsZero() {
			el := time.Since(injected)
			if el > 30*time.Millisecond {
				n.Conditions = []kube.Condition{{Type: "SysLogsXIDError", Status: "True"}}
			}
			if el > 60*time.Millisecond {
				n.Unschedulable = true
			}
			if el > 90*time.Millisecond && !moved {
				moved = true
				f.Pods[1].Phase = "Succeeded"
				node := "w2"
				if breakReschedule {
					node = "w1" // scheduler puts it straight back on the bad node
				}
				f.AddPod(kube.Pod{Namespace: "ml", Name: "b", NodeName: node, Phase: "Running", Ready: true, Created: time.Now().Add(2 * time.Second)}, map[string]string{"app": "x"})
			}
		}
		if !reverted.IsZero() && time.Since(reverted) > 30*time.Millisecond {
			n.Conditions, n.Unschedulable = nil, false
		}
		f.Nodes["w1"] = n
	}
	return f
}

func load(t *testing.T, y string) *scenario.Scenario {
	t.Helper()
	s, err := scenario.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func runIt(t *testing.T, s *scenario.Scenario, f *kube.Fake, skip bool) *scorecard.Card {
	t.Helper()
	inj, err := inject.New(s, f, inject.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	card, err := Run(context.Background(), Options{Scenario: s, Cluster: f, Injector: inj, SkipBaseline: skip, Log: &log, Version: "test"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, log.String())
	}
	return card
}

func statuses(c *scorecard.Card) map[string]scorecard.Status {
	m := map[string]scorecard.Status{}
	for _, ch := range c.Checks {
		m[ch.Name] = ch.Status
	}
	return m
}

func TestHealthyPlatformPasses(t *testing.T) {
	f := healthyPlatform(t, false)
	card := runIt(t, load(t, scen), f, false)
	if !card.Passed() {
		t.Fatalf("want pass, got %s: %+v", card.Result, card.Checks)
	}
	if card.InjectedAt.IsZero() || card.RevertedAt.IsZero() {
		t.Fatal("timestamps missing")
	}
	for _, ch := range card.Checks {
		if ch.Seconds <= 0 && ch.Status == scorecard.Pass && ch.Name != "cleared" && ch.Name != "uncordoned" {
			// fault-phase steps take >= 30ms in the simulation
			t.Errorf("%s: seconds=%v", ch.Name, ch.Seconds)
		}
	}
	if len(f.Execs) != 2 {
		t.Fatalf("want inject + revert, got %v", f.Execs)
	}
}

func TestPodBackOnBadNodeIsViolation(t *testing.T) {
	fast := strings.ReplaceAll(scen, "target: 2s, timeout: 3s", "target: 400ms, timeout: 500ms")
	card := runIt(t, load(t, fast), healthyPlatform(t, true), false)
	st := statuses(card)
	if st["rescheduled"] != scorecard.Violated || card.Passed() {
		t.Fatalf("statuses %v result %s", st, card.Result)
	}
}

func TestNoRemediationTimesOutAndStillReverts(t *testing.T) {
	f := healthyPlatform(t, false)
	f.Tick = nil // nothing reacts to the fault
	s := load(t, strings.ReplaceAll(scen, "target: 2s, timeout: 3s", "target: 100ms, timeout: 150ms"))
	card := runIt(t, s, f, false)
	st := statuses(card)
	if st["detected"] != scorecard.Timeout || st["cordoned"] != scorecard.Timeout || st["drained"] != scorecard.Skipped {
		t.Fatalf("statuses %v", st)
	}
	if card.Result != "fail" || len(f.Execs) != 2 {
		t.Fatalf("result %s execs %v", card.Result, f.Execs)
	}
	for _, ch := range card.Checks {
		if ch.Name == "detected" && (ch.Seconds != 0 || ch.Hint == "") {
			t.Fatalf("timed-out check should have no time and a hint: %+v", ch)
		}
	}
}

func TestLateIsAFail(t *testing.T) {
	s := load(t, scen)
	s.Checks[1].Target = scenario.Duration(10 * time.Millisecond) // cordon happens at ~60ms
	card := runIt(t, s, healthyPlatform(t, false), false)
	if st := statuses(card); st["cordoned"] != scorecard.Late || card.Passed() {
		t.Fatalf("statuses %v", st)
	}
}

func TestBaselineAbortsBeforeInjection(t *testing.T) {
	f := healthyPlatform(t, false)
	n := f.Nodes["w1"]
	n.Unschedulable = true
	f.Nodes["w1"] = n
	f.Tick = nil
	card := runIt(t, load(t, scen), f, false)
	if card.Result != "aborted" || len(f.Execs) != 0 {
		t.Fatalf("result %s execs %v", card.Result, f.Execs)
	}
	if !strings.Contains(strings.Join(card.Notes, " "), "already cordoned") {
		t.Fatalf("notes %v", card.Notes)
	}
}

func TestInterruptStillReverts(t *testing.T) {
	f := healthyPlatform(t, false)
	f.Tick = nil
	s := load(t, scen)
	inj, _ := inject.New(s, f, inject.Options{})
	c, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	card, err := Run(c, Options{Scenario: s, Cluster: f, Injector: inj})
	if err != nil {
		// the revert phase may fail on the cancelled context; the deferred
		// revert must still have run
		t.Logf("run: %v", err)
	}
	if card != nil {
		for _, ch := range card.Checks {
			if ch.Phase == "fault" && ch.Status != scorecard.Errored {
				t.Fatalf("%s: %s", ch.Name, ch.Status)
			}
		}
	}
	healthy := 0
	for _, e := range f.Execs {
		if strings.Contains(strings.Join(e, " "), "--mode healthy") {
			healthy++
		}
	}
	if healthy == 0 {
		t.Fatalf("fault left active after interrupt: %v", f.Execs)
	}
}

func TestOptionalCheckWithBadBaselineIsSkipped(t *testing.T) {
	y := strings.Replace(scen, "afterRevert:", `  - {name: alert, type: alert, required: false, alertmanager: "http://127.0.0.1:1", alertname: X, timeout: 3s}
afterRevert:`, 1)
	card := runIt(t, load(t, y), healthyPlatform(t, false), false)
	if st := statuses(card); st["alert"] != scorecard.Skipped || !card.Passed() {
		t.Fatalf("statuses %v result %s notes %v", st, card.Result, card.Notes)
	}
}
