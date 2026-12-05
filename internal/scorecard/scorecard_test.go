package scorecard

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func card() *Card {
	return &Card{
		Tool: "kube-gpu-gameday", Version: "test", Scenario: "s1", Context: "kind-lab", Node: "w1", GPU: "0", Backend: "mokka",
		Injection:  []string{"inject: kubectl ... nvml-mock-ctl fail --gpu 0 --mode lost"},
		InjectedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
		Checks: []Check{
			{Name: "detected", Type: "detected", Phase: "fault", Required: true, Status: Pass, Seconds: 4.2, Target: 60, Detail: "condition SysLogsXIDError=True"},
			{Name: "alert", Type: "alert", Phase: "fault", Required: false, Status: Timeout, Target: 120, Hint: DefaultHint("alert")},
		},
	}
}

func TestOptionalFailureDoesNotFail(t *testing.T) {
	c := card()
	c.Finalize()
	if !c.Passed() {
		t.Fatalf("optional timeout should not fail: %s", c.Result)
	}
	c.Checks[0].Status = Late
	c.Finalize()
	if c.Passed() {
		t.Fatal("late required check must fail")
	}
	a := card()
	a.Result = "aborted"
	a.Finalize()
	if a.Result != "aborted" {
		t.Fatal("aborted must stick")
	}
}

func TestMarkdownAndJSONRoundTrip(t *testing.T) {
	c := card()
	c.Finalize()
	var md bytes.Buffer
	if err := c.WriteMarkdown(&md); err != nil {
		t.Fatal(err)
	}
	s := md.String()
	for _, want := range []string{"# GPU game day: s1 — PASS", "| detected | fault | ✅ pass | 4.2s | 60s |", "alert (optional)", "## Fix list", "reach a person"} {
		if !strings.Contains(s, want) {
			t.Errorf("markdown missing %q:\n%s", want, s)
		}
	}
	var js bytes.Buffer
	if err := c.WriteJSON(&js); err != nil {
		t.Fatal(err)
	}
	back, err := ReadJSON(&js)
	if err != nil {
		t.Fatal(err)
	}
	if back.Checks[0].Seconds != 4.2 || back.Result != "pass" {
		t.Fatalf("round trip: %+v", back)
	}
}
