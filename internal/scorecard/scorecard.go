// Package scorecard is the game-day result: per check, pass or fail and the
// seconds it took against its target, as JSON and Markdown.
package scorecard

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// Status of one check.
type Status string

const (
	Pass     Status = "pass"
	Late     Status = "late"     // happened, but after the target
	Timeout  Status = "timeout"  // never happened before the timeout
	Violated Status = "violated" // something that must not happen did
	Skipped  Status = "skipped"  // a check it depends on did not pass, or the phase did not run
	Errored  Status = "error"
)

// Failed reports whether the status counts against the result.
func (s Status) Failed() bool { return s != Pass }

// Check is one row.
type Check struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Phase    string  `json:"phase"` // fault | revert
	Required bool    `json:"required"`
	Status   Status  `json:"status"`
	Seconds  float64 `json:"seconds,omitempty"`        // from t0 to done
	Target   float64 `json:"targetSeconds,omitempty"`  // 0 = no target
	Timeout  float64 `json:"timeoutSeconds,omitempty"` // how long it waited at most
	Detail   string  `json:"detail,omitempty"`
	Hint     string  `json:"hint,omitempty"`
}

// Card is the whole result.
type Card struct {
	Tool        string    `json:"tool"`
	Version     string    `json:"version"`
	Scenario    string    `json:"scenario"`
	Description string    `json:"description,omitempty"`
	Context     string    `json:"context"`
	Node        string    `json:"node"`
	GPU         string    `json:"gpu"`
	Backend     string    `json:"backend"`
	Injection   []string  `json:"injection"`
	StartedAt   time.Time `json:"startedAt"`
	InjectedAt  time.Time `json:"injectedAt"`
	RevertedAt  time.Time `json:"revertedAt,omitempty"`
	FinishedAt  time.Time `json:"finishedAt"`
	Checks      []Check   `json:"checks"`
	Result      string    `json:"result"` // pass | fail | aborted
	Notes       []string  `json:"notes,omitempty"`
}

// Finalize sets Result from the required checks.
func (c *Card) Finalize() {
	if c.Result == "aborted" {
		return
	}
	c.Result = "pass"
	for _, ch := range c.Checks {
		if ch.Required && ch.Status.Failed() {
			c.Result = "fail"
		}
	}
}

// Passed reports whether every required check passed.
func (c *Card) Passed() bool { return c.Result == "pass" }

// WriteJSON writes the card as indented JSON.
func (c *Card) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(c)
}

// ReadJSON reads a card written by WriteJSON.
func ReadJSON(r io.Reader) (*Card, error) {
	var c Card
	if err := json.NewDecoder(r).Decode(&c); err != nil {
		return nil, fmt.Errorf("read scorecard: %w", err)
	}
	return &c, nil
}

func secs(f float64) string {
	if f == 0 {
		return "–"
	}
	if f < 10 {
		return fmt.Sprintf("%.1fs", f)
	}
	return fmt.Sprintf("%.0fs", f)
}

func icon(s Status) string {
	switch s {
	case Pass:
		return "✅ pass"
	case Late:
		return "🟠 late"
	case Timeout:
		return "❌ timeout"
	case Violated:
		return "❌ violated"
	case Skipped:
		return "⏭️ skipped"
	}
	return "❌ error"
}

func cell(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "|", "\\|"), "\n", " ")
}

// DefaultHint is the fix suggestion for a failed check type, used when the
// scenario gives none.
func DefaultHint(checkType string) string {
	switch checkType {
	case "detected":
		return "Nothing on the node reported the fault. Check that a GPU health monitor (e.g. NVSentinel, or your cloud's node monitoring agent) runs on this node and watches Xids/NVML health."
	case "cordoned":
		return "The fault was not followed by a cordon. Enable automatic quarantine (e.g. NVSentinel fault-quarantine, or your cloud's node auto-repair)."
	case "drained":
		return "GPU workloads stayed on the faulty node. Enable a drainer and check PodDisruptionBudgets and the eviction mode."
	case "rescheduled":
		return "The workload did not come back on healthy nodes in time. Check spare GPU capacity, PDBs, priority classes and scheduling constraints."
	case "alert":
		return "No alert fired. Add an alert on GPU health (DCGM Xid metric, node condition or cordon) and route it to a watched receiver."
	case "http":
		return "The service did not recover in time. Check replica count across GPU nodes, readiness probes and model load time."
	case "command", "log":
		return "The job did not resume. Check checkpoint frequency and automatic restart from the latest checkpoint."
	case "uncordoned", "cleared":
		return "The node did not return to service after the fault cleared. Check the remediation/uncordon path and whether faults are latched (Xid/ECC usually are)."
	}
	return ""
}

// WriteMarkdown renders the card for a client report.
func (c *Card) WriteMarkdown(w io.Writer) error {
	var b strings.Builder
	result := strings.ToUpper(c.Result)
	fmt.Fprintf(&b, "# GPU game day: %s — %s\n\n", c.Scenario, result)
	if c.Description != "" {
		fmt.Fprintf(&b, "%s\n\n", c.Description)
	}
	fmt.Fprintf(&b, "- **Cluster context:** `%s`\n", c.Context)
	fmt.Fprintf(&b, "- **Node / GPU:** `%s` / `%s`\n", c.Node, c.GPU)
	fmt.Fprintf(&b, "- **Injector:** %s\n", c.Backend)
	if !c.InjectedAt.IsZero() {
		fmt.Fprintf(&b, "- **Fault injected:** %s\n", c.InjectedAt.UTC().Format(time.RFC3339))
	}
	if !c.RevertedAt.IsZero() {
		fmt.Fprintf(&b, "- **Fault cleared:** %s\n", c.RevertedAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("\n| Check | Phase | Result | Time | Target | Observed |\n|---|---|---|---|---|---|\n")
	for _, ch := range c.Checks {
		name := ch.Name
		if !ch.Required {
			name += " (optional)"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", cell(name), ch.Phase, icon(ch.Status), secs(ch.Seconds), secs(ch.Target), cell(ch.Detail))
	}
	var fixes []string
	for _, ch := range c.Checks {
		if ch.Status.Failed() && ch.Status != Skipped && ch.Hint != "" {
			fixes = append(fixes, fmt.Sprintf("- **%s:** %s", ch.Name, ch.Hint))
		}
	}
	if len(fixes) > 0 {
		b.WriteString("\n## Fix list\n\n" + strings.Join(fixes, "\n") + "\n")
	}
	b.WriteString("\n## Questions this tool cannot answer\n\n")
	b.WriteString("- Did the alert reach a person who would act on it, and how long did they take?\n")
	b.WriteString("- How much work did running jobs lose (time since their last checkpoint)?\n")
	b.WriteString("- Would the same recovery happen at 3am, at peak load, or with two nodes failing at once?\n")
	if len(c.Injection) > 0 {
		b.WriteString("\n## How the fault was injected\n\n")
		for _, l := range c.Injection {
			fmt.Fprintf(&b, "- `%s`\n", strings.ReplaceAll(l, "`", "'"))
		}
	}
	if len(c.Notes) > 0 {
		b.WriteString("\n## Notes\n\n")
		for _, n := range c.Notes {
			fmt.Fprintf(&b, "- %s\n", n)
		}
	}
	fmt.Fprintf(&b, "\n_Generated by %s %s._\n", c.Tool, c.Version)
	_, err := io.WriteString(w, b.String())
	return err
}
