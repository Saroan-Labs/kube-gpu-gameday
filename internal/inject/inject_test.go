package inject

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/saroan-labs/kube-gpu-gameday/internal/kube"
	"github.com/saroan-labs/kube-gpu-gameday/internal/scenario"
)

func mokkaScenario(cmd, mode string, xid, temp int) *scenario.Scenario {
	return &scenario.Scenario{
		Target: scenario.Target{Node: "w1", GPU: "0"},
		Inject: scenario.Inject{Backend: "mokka", Mokka: &scenario.MokkaInject{
			Namespace: "mokka", PodSelector: "app.kubernetes.io/name=nvml-mock", Command: cmd, Mode: mode, XID: xid, TempC: temp,
		}},
	}
}

func TestMokkaCommands(t *testing.T) {
	f := kube.NewFake()
	f.AddPod(kube.Pod{Namespace: "mokka", Name: "nvml-mock-old", NodeName: "w1", Phase: "Running", Deleting: true}, map[string]string{"app.kubernetes.io/name": "nvml-mock"})
	f.AddPod(kube.Pod{Namespace: "mokka", Name: "nvml-mock-x", NodeName: "w2", Phase: "Running"}, map[string]string{"app.kubernetes.io/name": "nvml-mock"})
	f.AddPod(kube.Pod{Namespace: "mokka", Name: "nvml-mock-y", NodeName: "w1", Phase: "Running"}, map[string]string{"app.kubernetes.io/name": "nvml-mock"})

	inj, err := New(mokkaScenario("fail", "ecc_uncorrectable", 79, 0), f, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := inj.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if err := inj.Inject(ctx); err != nil {
		t.Fatal(err)
	}
	if err := inj.Revert(ctx); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"mokka", "nvml-mock-y", "", "nvml-mock-ctl", "fail", "--gpu", "0", "--mode", "ecc_uncorrectable", "--xid", "79"},
		{"mokka", "nvml-mock-y", "", "nvml-mock-ctl", "fail", "--gpu", "0", "--mode", "healthy"},
	}
	if !reflect.DeepEqual(f.Execs, want) {
		t.Fatalf("execs:\n got %v\nwant %v", f.Execs, want)
	}
	if plan := strings.Join(inj.Plan(), "\n"); !strings.Contains(plan, "kubectl --context fake exec -n mokka nvml-mock-y -- nvml-mock-ctl fail") || !strings.Contains(plan, "kernelLog") {
		t.Fatalf("plan: %s", plan)
	}

	temp := &Mokka{cfg: *mokkaScenario("temp", "", 0, 142).Inject.Mokka, gpu: "all"}
	if got := strings.Join(temp.InjectCmd(), " "); got != "nvml-mock-ctl temp --gpu all 142" {
		t.Fatal(got)
	}
	if got := strings.Join(temp.RevertCmd(), " "); got != "nvml-mock-ctl reset --gpu all" {
		t.Fatal(got)
	}
}

func TestMokkaNoPod(t *testing.T) {
	inj, _ := New(mokkaScenario("fail", "lost", 0, 0), kube.NewFake(), Options{})
	if err := inj.Prepare(context.Background()); err == nil || !strings.Contains(err.Error(), "is Mokka") {
		t.Fatalf("err = %v", err)
	}
}

func dcgmiScenario() *scenario.Scenario {
	return &scenario.Scenario{
		Target: scenario.Target{Node: "g1", GPU: "0"},
		Inject: scenario.Inject{Backend: "dcgmi", DCGMI: &scenario.DCGMIInject{
			Namespace: "default", Pod: "xid-inject", GPUID: 0, XID: 79, FieldID: 230, AllowLabel: "kube-gpu-gameday/allow-irreversible=true",
		}},
	}
}

func TestDCGMIRails(t *testing.T) {
	f := kube.NewFake()
	if _, err := New(dcgmiScenario(), f, Options{}); !errors.Is(err, ErrIrreversible) {
		t.Fatalf("want ErrIrreversible, got %v", err)
	}
	f.Nodes["g1"] = kube.Node{Name: "g1", Labels: map[string]string{}}
	inj, err := New(dcgmiScenario(), f, Options{AllowIrreversible: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := inj.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "opt-in label") {
		t.Fatalf("unlabelled node: %v", err)
	}
	f.Nodes["g1"] = kube.Node{Name: "g1", Labels: map[string]string{"kube-gpu-gameday/allow-irreversible": "true"}}
	f.AddPod(kube.Pod{Namespace: "default", Name: "xid-inject", NodeName: "other", Phase: "Running"}, nil)
	if err := inj.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "not running on node g1") {
		t.Fatalf("pod elsewhere: %v", err)
	}
	f.Pods[0].NodeName = "g1"
	if err := inj.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	f.OnExec = func(*kube.Fake, []string) (string, error) { return "Successfully injected field info.\n", nil }
	if err := inj.Inject(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"default", "xid-inject", "", "dcgmi", "test", "--inject", "--gpuid", "0", "-f", "230", "-v", "79"}
	if !reflect.DeepEqual(f.Execs[0], want) {
		t.Fatalf("exec: %v", f.Execs[0])
	}
	f.OnExec = func(*kube.Fake, []string) (string, error) { return "Usage: dcgmi ...", nil }
	if err := inj.Inject(ctx); err == nil {
		t.Fatal("help output must not count as success")
	}
	if inj.CanRevert() || inj.Revert(ctx) == nil {
		t.Fatal("dcgmi must not revert")
	}
}

func TestManual(t *testing.T) {
	var out strings.Builder
	s := &scenario.Scenario{Target: scenario.Target{Node: "n"}, Inject: scenario.Inject{Backend: "manual", Manual: &scenario.ManualInject{Instructions: "pull it"}}}
	inj, _ := New(s, kube.NewFake(), Options{In: strings.NewReader("\n"), Out: &out})
	if err := inj.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := inj.Inject(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "pull it") || !strings.Contains(out.String(), "press Enter") {
		t.Fatalf("out: %s", out.String())
	}
}
