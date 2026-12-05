package kube

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestNewKubectlRequiresContext(t *testing.T) {
	for _, c := range []string{"", "  "} {
		if _, err := NewKubectl("", c, nil); !errors.Is(err, ErrNoContext) {
			t.Fatalf("context %q: err=%v, want ErrNoContext", c, err)
		}
	}
}

const nodeJSONFixture = `{
 "metadata": {"name": "w1", "labels": {"nvidia.com/gpu.present": "true"}},
 "spec": {"unschedulable": true, "taints": [{"key": "nvidia.com/gpu-error", "value": "fatal", "effect": "NoSchedule"}]},
 "status": {"conditions": [{"type": "SysLogsXIDError", "status": "True", "message": "Xid 79"}],
            "allocatable": {"nvidia.com/gpu": "7"}}}`

const podsJSONFixture = `{"items": [
 {"metadata": {"name": "a", "namespace": "ml", "creationTimestamp": "2026-12-03T10:00:00Z",
               "ownerReferences": [{"kind": "ReplicaSet"}]},
  "spec": {"nodeName": "w2"},
  "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}]}},
 {"metadata": {"name": "b", "namespace": "ml", "creationTimestamp": "2026-12-03T09:00:00Z",
               "deletionTimestamp": "2026-12-03T10:01:00Z"},
  "spec": {"nodeName": "w1"},
  "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "False"}]}}]}`

func TestKubectlCallsArePinned(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		switch args[4] { // args[0:4] = --context X --kubeconfig Y
		case "get":
			if args[5] == "node" {
				return []byte(nodeJSONFixture), nil
			}
			return []byte(podsJSONFixture), nil
		}
		return []byte("ok"), nil
	}
	k, err := NewKubectl("/tmp/kc", "kind-lab", run)
	if err != nil {
		t.Fatal(err)
	}
	n, err := k.GetNode(context.Background(), "w1")
	if err != nil {
		t.Fatal(err)
	}
	if !n.Unschedulable || !n.HasTaint("nvidia.com/gpu-error") || n.Allocatable["nvidia.com/gpu"] != "7" {
		t.Fatalf("node decoded wrong: %+v", n)
	}
	if c, ok := n.Condition("SysLogsXIDError"); !ok || c.Status != "True" {
		t.Fatalf("condition: %+v", c)
	}
	pods, err := k.ListPods(context.Background(), "ml", "app=x", "w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 2 || !pods[0].Ready || pods[1].Ready || !pods[1].Deleting || pods[0].OwnerKinds[0] != "ReplicaSet" {
		t.Fatalf("pods decoded wrong: %+v", pods)
	}
	if _, err := k.Exec(context.Background(), "mokka", "p", "", []string{"nvml-mock-ctl", "status"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if c[0] != "kubectl" || c[1] != "--context" || c[2] != "kind-lab" || c[3] != "--kubeconfig" {
			t.Fatalf("call not pinned to context: %v", c)
		}
	}
	wantPods := "kubectl --context kind-lab --kubeconfig /tmp/kc get pods -o json -n ml -l app=x --field-selector spec.nodeName=w1"
	if got := strings.Join(calls[1], " "); got != wantPods {
		t.Fatalf("pods call:\n got %s\nwant %s", got, wantPods)
	}
	wantExec := []string{"kubectl", "--context", "kind-lab", "--kubeconfig", "/tmp/kc", "exec", "-n", "mokka", "p", "--", "nvml-mock-ctl", "status"}
	if !reflect.DeepEqual(calls[2], wantExec) {
		t.Fatalf("exec call: %v", calls[2])
	}
}

func TestFakeSelector(t *testing.T) {
	f := NewFake()
	f.AddPod(Pod{Namespace: "ml", Name: "a", NodeName: "w1"}, map[string]string{"app": "x", "tier": "gpu"})
	f.AddPod(Pod{Namespace: "ml", Name: "b", NodeName: "w2"}, map[string]string{"app": "y"})
	got, _ := f.ListPods(context.Background(), "ml", "app=x,tier", "")
	if len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("got %+v", got)
	}
	got, _ = f.ListPods(context.Background(), "", "", "w2")
	if len(got) != 1 || got[0].Name != "b" {
		t.Fatalf("got %+v", got)
	}
}
