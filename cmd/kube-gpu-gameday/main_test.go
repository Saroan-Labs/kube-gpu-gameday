package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/saroan-labs/kube-gpu-gameday/internal/scorecard"
)

func runCLI(t *testing.T, args ...string) (int, string, error) {
	t.Helper()
	var out bytes.Buffer
	code, err := run(context.Background(), args, strings.NewReader(""), &out)
	return code, out.String(), err
}

func TestHelpVersion(t *testing.T) {
	if code, out, _ := runCLI(t, "--help"); code != 0 || !strings.Contains(out, "Usage:") {
		t.Fatalf("help: %d", code)
	}
	if code, out, _ := runCLI(t, "version"); code != 0 || !strings.Contains(out, "kube-gpu-gameday/v1") {
		t.Fatalf("version: %s", out)
	}
}

func TestValidateExamples(t *testing.T) {
	files, _ := filepath.Glob("../../examples/*.yaml")
	for _, f := range files {
		if code, _, err := runCLI(t, "validate", "-f", f); code != 0 {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestDryRunNeedsNoCluster(t *testing.T) {
	code, out, err := runCLI(t, "run", "-f", "../../examples/mokka-xid79-ecc.yaml", "--dry-run")
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	for _, want := range []string{"DRY RUN", "nvml-mock-ctl fail --gpu 0 --mode ecc_uncorrectable --xid 79", "--mode healthy", "rescheduled", "after rescheduled"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	code, out, _ = runCLI(t, "run", "-f", "../../examples/dcgmi-xid79-eks.yaml", "--dry-run")
	if code != 0 || !strings.Contains(out, "IRREVERSIBLE") || !strings.Contains(out, "dcgmi test --inject --gpuid 0 -f 230 -v 79") {
		t.Fatalf("dcgmi dry run:\n%s", out)
	}
}

func TestLiveRunRails(t *testing.T) {
	// No --context: refused before any kubectl call.
	code, _, err := runCLI(t, "run", "-f", "../../examples/mokka-xid79-ecc.yaml")
	if code != 1 || err == nil || !strings.Contains(err.Error(), "--context") {
		t.Fatalf("no context: code=%d err=%v", code, err)
	}
	// dcgmi without the flag: refused.
	code, _, err = runCLI(t, "run", "-f", "../../examples/dcgmi-xid79-eks.yaml", "--context", "kind-x")
	if code != 1 || err == nil || !strings.Contains(err.Error(), "irreversible") {
		t.Fatalf("dcgmi: code=%d err=%v", code, err)
	}
	// Confirmation must match the context name exactly (stdin is empty here).
	code, _, err = runCLI(t, "run", "-f", "../../examples/mokka-xid79-ecc.yaml", "--context", "kind-x")
	if code != 1 || err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("confirm: code=%d err=%v", code, err)
	}
}

func TestArgErrors(t *testing.T) {
	for _, args := range [][]string{{"nope"}, {"run"}, {"validate"}, {"report"}, {"run", "-f", "/does/not/exist.yaml", "--dry-run"}} {
		if code, _, err := runCLI(t, args...); code != 1 || err == nil {
			t.Errorf("%v: code=%d err=%v", args, code, err)
		}
	}
}

func TestReport(t *testing.T) {
	dir := t.TempDir()
	c := &scorecard.Card{Tool: "kube-gpu-gameday", Scenario: "s", Result: "fail", Checks: []scorecard.Check{{Name: "cordoned", Status: scorecard.Timeout, Required: true, Hint: "enable quarantine"}}}
	if err := writeCard(c, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "scorecard.md")); err != nil {
		t.Fatal(err)
	}
	code, out, err := runCLI(t, "report", "-f", filepath.Join(dir, "scorecard.json"))
	if code != 0 || err != nil || !strings.Contains(out, "FAIL") || !strings.Contains(out, "enable quarantine") {
		t.Fatalf("report: %d %v\n%s", code, err, out)
	}
}
