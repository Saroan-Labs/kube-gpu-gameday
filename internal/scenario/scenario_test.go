package scenario

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExamplesValidate(t *testing.T) {
	files, err := filepath.Glob("../../examples/*.yaml")
	if err != nil || len(files) < 4 {
		t.Fatalf("examples: %v %v", files, err)
	}
	for _, f := range files {
		if _, err := Load(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

const minimal = `
apiVersion: kube-gpu-gameday/v1
name: t
target: {node: w1}
inject:
  backend: mokka
  mokka: {mode: lost, xid: 79}
checks:
  - type: detected
    target: 90
  - type: cordoned
    target: 2m
    timeout: 5m
`

func TestDefaults(t *testing.T) {
	s, err := Parse(strings.NewReader(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if s.Target.GPU != "0" || s.Inject.Mokka.Namespace != "mokka" || s.Inject.Mokka.PodSelector != "app.kubernetes.io/name=nvml-mock" || s.Inject.Mokka.Command != "fail" {
		t.Fatalf("defaults: %+v %+v", s.Target, s.Inject.Mokka)
	}
	d := s.Checks[0]
	if d.Name != "detected" || d.Target.D() != 90*time.Second || d.Timeout.D() != 10*time.Minute || d.Signals.Empty() || !d.IsRequired() {
		t.Fatalf("check defaults: %+v", d)
	}
	if !s.RevertEnabled() {
		t.Fatal("mokka should revert by default")
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]string{
		"field nope not found": strings.Replace(minimal, "name: t", "name: t\nnope: 1", 1),
		"apiVersion":           strings.Replace(minimal, "kube-gpu-gameday/v1", "v2", 1),
		"mode must be":         strings.Replace(minimal, "mode: lost", "mode: melted", 1),
		"needs a workload": minimal + `  - type: drained
`,
		"target (": strings.Replace(minimal, "timeout: 5m", "timeout: 1m", 1),
		"must name another check": minimal + `  - {name: x, type: cordoned, after: nope}
`,
		"duplicate check name": minimal + `  - type: cordoned
`,
		"afterRevert checks need": strings.Replace(minimal, "xid: 79}", "xid: 79, revert: false}", 1) + `afterRevert:
  - type: uncordoned
`,
		"alertmanager URL": minimal + `  - type: alert
`,
		"target.gpu": strings.Replace(minimal, "{node: w1}", "{node: w1, gpu: two}", 1),
	}
	for want, y := range cases {
		_, err := Parse(strings.NewReader(y))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}

func TestDCGMIRules(t *testing.T) {
	y := `
apiVersion: kube-gpu-gameday/v1
name: d
target: {node: n1, gpu: all}
inject:
  backend: dcgmi
  dcgmi: {namespace: default, pod: p, xid: 79, allowLabel: "nolabel"}
checks: [{type: detected}]
`
	_, err := Parse(strings.NewReader(y))
	for _, want := range []string{"allowLabel", "takes one GPU"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q in %v", want, err)
		}
	}
	y = strings.Replace(strings.Replace(y, "gpu: all", "gpu: \"0\"", 1), `"nolabel"`, "a/b=true", 1)
	s, err := Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	if s.Inject.DCGMI.FieldID != 230 || s.RevertEnabled() {
		t.Fatalf("dcgmi: field %d revert %v", s.Inject.DCGMI.FieldID, s.RevertEnabled())
	}
}

func TestAfterCycle(t *testing.T) {
	y := minimal + `  - {name: a, type: cordoned, after: b}
  - {name: b, type: cordoned, after: a}
`
	if _, err := Parse(strings.NewReader(y)); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("err = %v", err)
	}
}
