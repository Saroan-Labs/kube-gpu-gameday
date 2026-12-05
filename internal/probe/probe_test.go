package probe

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/saroan-labs/kube-gpu-gameday/internal/kube"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scenario"
)

var ctx = context.Background()

func env(f *kube.Fake) Env {
	return Env{Cluster: f, Node: "w1", Workload: &scenario.Workload{Namespace: "ml", Selector: "app=x", MinReady: 1}}
}

func TestSignals(t *testing.T) {
	f := kube.NewFake()
	f.Nodes["w1"] = kube.Node{Name: "w1", Allocatable: map[string]string{"nvidia.com/gpu": "8"}}
	p, _ := New(scenario.Check{Type: "detected", Signals: scenario.DefaultSignals()}, env(f))
	if err := p.Baseline(ctx); err != nil {
		t.Fatal(err)
	}
	if r := p.Poll(ctx, time.Now()); r.Done {
		t.Fatal("no signal yet")
	}
	f.Nodes["w1"] = kube.Node{Name: "w1", Allocatable: map[string]string{"nvidia.com/gpu": "7"}}
	if r := p.Poll(ctx, time.Now()); !r.Done || !strings.Contains(r.Detail, "8→7") {
		t.Fatalf("allocatable drop: %+v", r)
	}
	f.Nodes["w1"] = kube.Node{Name: "w1", Allocatable: map[string]string{"nvidia.com/gpu": "8"},
		Conditions: []kube.Condition{{Type: "SysLogsXIDError", Status: "True", Message: "Xid 79"}}}
	if r := p.Poll(ctx, time.Now()); !r.Done || !strings.Contains(r.Detail, "SysLogsXIDError=True (Xid 79)") {
		t.Fatalf("condition: %+v", r)
	}
	f.Nodes["w1"] = kube.Node{Name: "w1", Conditions: []kube.Condition{{Type: "AcceleratedHardwareReady", Status: "False"}}}
	if r := p.Poll(ctx, time.Now()); !r.Done {
		t.Fatalf("EKS condition: %+v", r)
	}

	// Baseline refuses when the fault is already visible.
	if err := p.Baseline(ctx); err == nil {
		t.Fatal("baseline should fail with a signal present")
	}

	// cleared is the inverse.
	f.Nodes["w1"] = kube.Node{Name: "w1", Allocatable: map[string]string{"nvidia.com/gpu": "8"}, Taints: []kube.Taint{{Key: "nvidia.com/gpu-error"}}}
	c, _ := New(scenario.Check{Type: "cleared", Signals: scenario.DefaultSignals()}, env(f))
	if err := c.Baseline(ctx); err != nil {
		t.Fatal(err)
	}
	if r := c.Poll(ctx, time.Now()); r.Done {
		t.Fatal("taint still there")
	}
	f.Nodes["w1"] = kube.Node{Name: "w1", Allocatable: map[string]string{"nvidia.com/gpu": "8"}}
	if r := c.Poll(ctx, time.Now()); !r.Done {
		t.Fatalf("cleared: %+v", r)
	}
}

func TestCordon(t *testing.T) {
	f := kube.NewFake()
	f.Nodes["w1"] = kube.Node{Name: "w1", Unschedulable: true}
	p, _ := New(scenario.Check{Type: "cordoned"}, env(f))
	if err := p.Baseline(ctx); err == nil {
		t.Fatal("already cordoned must fail baseline")
	}
	f.Nodes["w1"] = kube.Node{Name: "w1", Unschedulable: true, Labels: map[string]string{"k8saas.nvidia.com/cordon-by": "fault-quarantine"}}
	if r := p.Poll(ctx, time.Now()); !r.Done || !strings.Contains(r.Detail, "fault-quarantine") {
		t.Fatalf("%+v", r)
	}
	u, _ := New(scenario.Check{Type: "uncordoned"}, env(f))
	if r := u.Poll(ctx, time.Now()); r.Done {
		t.Fatal("still cordoned")
	}
}

func TestDrainAndReschedule(t *testing.T) {
	f := kube.NewFake()
	t0 := time.Now()
	lbl := map[string]string{"app": "x"}
	f.AddPod(kube.Pod{Namespace: "ml", Name: "a", NodeName: "w1", Phase: "Running", Ready: true, Created: t0.Add(-time.Hour)}, lbl)

	d, _ := New(scenario.Check{Type: "drained"}, env(f))
	r, _ := New(scenario.Check{Type: "rescheduled"}, env(f))
	if err := d.Baseline(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Baseline(ctx); err != nil {
		t.Fatal(err)
	}
	if res := d.Poll(ctx, t0); res.Done {
		t.Fatal("not drained yet")
	}
	if res := r.Poll(ctx, t0); res.Done {
		t.Fatal("pod is on the faulted node, not rescheduled")
	}
	f.Pods[0].Deleting = true
	f.AddPod(kube.Pod{Namespace: "ml", Name: "b", NodeName: "w2", Phase: "Running", Ready: true, Created: t0.Add(5 * time.Second)}, lbl)
	if res := d.Poll(ctx, t0); res.Done {
		t.Fatal("terminating pod still holds the node")
	}
	if res := r.Poll(ctx, t0); !res.Done {
		t.Fatalf("rescheduled: %+v", res)
	}
	f.Pods[0].Phase = "Succeeded"
	if res := d.Poll(ctx, t0); !res.Done {
		t.Fatalf("drained: %+v", res)
	}
	// A new pod landing back on the bad node is a violation.
	f.AddPod(kube.Pod{Namespace: "ml", Name: "c", NodeName: "w1", Phase: "Pending", Created: t0.Add(10 * time.Second)}, lbl)
	if res := r.Poll(ctx, t0); res.Violation == "" {
		t.Fatalf("want violation, got %+v", res)
	}

	// Baselines refuse a workload that is not on the node at all.
	g := kube.NewFake()
	g.AddPod(kube.Pod{Namespace: "ml", Name: "z", NodeName: "w2", Phase: "Running", Ready: true}, lbl)
	d2, _ := New(scenario.Check{Type: "drained"}, env(g))
	r2, _ := New(scenario.Check{Type: "rescheduled"}, env(g))
	if d2.Baseline(ctx) == nil || r2.Baseline(ctx) == nil {
		t.Fatal("baselines should fail when nothing runs on the node")
	}
}

func TestAlert(t *testing.T) {
	var firing atomic.Bool
	var lastQuery atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQuery.Store(r.URL.RawQuery)
		if r.URL.Path != "/api/v2/alerts" {
			http.NotFound(w, r)
			return
		}
		if firing.Load() {
			_, _ = w.Write([]byte(`[{"labels":{"alertname":"GPUXidError","node":"w1"},"status":{"state":"active"}}]`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	c := scenario.Check{Type: "alert", Alertmanager: srv.URL + "/", Alertname: "GPUXidError", Matchers: map[string]string{"node": "w1"}}
	p, _ := New(c, Env{})
	if err := p.Baseline(ctx); err != nil {
		t.Fatal(err)
	}
	if r := p.Poll(ctx, time.Now()); r.Done {
		t.Fatal("not firing")
	}
	q := lastQuery.Load().(string)
	if !strings.Contains(q, "filter=alertname%3D%22GPUXidError%22") || !strings.Contains(q, "filter=node%3D%22w1%22") || !strings.Contains(q, "active=true") {
		t.Fatalf("query: %s", q)
	}
	firing.Store(true)
	if r := p.Poll(ctx, time.Now()); !r.Done {
		t.Fatalf("%+v", r)
	}
	if err := p.Baseline(ctx); err == nil {
		t.Fatal("already firing must fail baseline")
	}
}

func TestHTTPRecovery(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	p, _ := New(scenario.Check{Type: "http", URL: srv.URL, ExpectStatus: 200, Consecutive: 2}, Env{})
	if err := p.Baseline(ctx); err != nil {
		t.Fatal(err)
	}
	healthy.Store(false)
	if r := p.Poll(ctx, time.Now()); r.Done || !strings.Contains(r.Detail, "503") {
		t.Fatalf("%+v", r)
	}
	healthy.Store(true)
	if r := p.Poll(ctx, time.Now()); r.Done {
		t.Fatal("needs 2 in a row")
	}
	if r := p.Poll(ctx, time.Now()); !r.Done || !strings.Contains(r.Detail, "recovered") {
		t.Fatalf("%+v", r)
	}
}

func TestCommandAndLog(t *testing.T) {
	var gotEnv []string
	calls := 0
	e := Env{Cluster: kube.NewFake(), Node: "w1", RunCommand: func(_ context.Context, argv, env []string) error {
		calls++
		gotEnv = env
		if calls < 2 {
			return errors.New("exit 1")
		}
		return nil
	}}
	p, _ := New(scenario.Check{Type: "command", Command: []string{"check.sh"}}, e)
	if r := p.Poll(ctx, time.Now()); r.Done {
		t.Fatal("first call fails")
	}
	if r := p.Poll(ctx, time.Now()); !r.Done || gotEnv[0] != "GAMEDAY_NODE=w1" {
		t.Fatalf("%+v %v", r, gotEnv)
	}

	f := kube.NewFake()
	f.AddPod(kube.Pod{Namespace: "training", Name: "j-1", Phase: "Running"}, map[string]string{"job": "ft"})
	f.LogsBy["training/j-1"] = "step 10\nloading...\n"
	l, err := New(scenario.Check{Type: "log", Namespace: "training", Selector: "job=ft", Pattern: "(?i)resumed from checkpoint"}, Env{Cluster: f})
	if err != nil {
		t.Fatal(err)
	}
	if r := l.Poll(ctx, time.Now()); r.Done {
		t.Fatal("not yet")
	}
	f.LogsBy["training/j-1"] += "Resumed from checkpoint step-9000\n"
	if r := l.Poll(ctx, time.Now()); !r.Done {
		t.Fatalf("%+v", r)
	}
}
