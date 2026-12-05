package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/saroan-labs/kube-gpu-gameday/internal/scenario"
)

// alertProbe: a named alert is active in Alertmanager (API v2).
// It cannot tell whether a human saw it; the scorecard asks that question.
type alertProbe struct {
	env Env
	c   scenario.Check
}

type amAlert struct {
	Labels map[string]string `json:"labels"`
	Status struct {
		State string `json:"state"`
	} `json:"status"`
}

// AlertsURL builds the Alertmanager v2 query for the check.
func AlertsURL(c scenario.Check) string {
	q := url.Values{}
	q.Set("active", "true")
	q.Add("filter", fmt.Sprintf("alertname=%q", c.Alertname))
	keys := make([]string, 0, len(c.Matchers))
	for k := range c.Matchers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		q.Add("filter", fmt.Sprintf("%s=%q", k, c.Matchers[k]))
	}
	if c.Receiver != "" {
		q.Set("receiver", c.Receiver)
	}
	return strings.TrimRight(c.Alertmanager, "/") + "/api/v2/alerts?" + q.Encode()
}

func (p *alertProbe) fetch(ctx context.Context) ([]amAlert, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, AlertsURL(p.c), nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.env.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("alertmanager: HTTP %d", resp.StatusCode)
	}
	var alerts []amAlert
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&alerts); err != nil {
		return nil, fmt.Errorf("alertmanager: %w", err)
	}
	var active []amAlert
	for _, a := range alerts {
		if a.Status.State == "" || a.Status.State == "active" {
			active = append(active, a)
		}
	}
	return active, nil
}

func (p *alertProbe) Baseline(ctx context.Context) error {
	active, err := p.fetch(ctx)
	if err != nil {
		return err
	}
	if len(active) > 0 {
		return fmt.Errorf("alert %s is already firing before the fault", p.c.Alertname)
	}
	return nil
}

func (p *alertProbe) Poll(ctx context.Context, _ time.Time) Result {
	active, err := p.fetch(ctx)
	if err != nil {
		return Result{Detail: err.Error()}
	}
	if len(active) > 0 {
		return Result{Done: true, Detail: fmt.Sprintf("%s firing (%d alert(s))", p.c.Alertname, len(active))}
	}
	return Result{Detail: p.c.Alertname + " not firing"}
}

// httpProbe: the service answers with the expected status within maxLatency,
// N times in a row. It reports whether it ever saw the service degrade.
type httpProbe struct {
	env      Env
	c        scenario.Check
	streak   int
	degraded bool
	lastErr  string
}

func (p *httpProbe) once(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.c.URL, nil)
	if err != nil {
		return err
	}
	start := time.Now()
	resp, err := p.env.HTTP.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	lat := time.Since(start)
	if resp.StatusCode != p.c.ExpectStatus {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if p.c.MaxLatency > 0 && lat > p.c.MaxLatency.D() {
		return fmt.Errorf("latency %s > %s", lat.Round(time.Millisecond), p.c.MaxLatency.D())
	}
	return nil
}

func (p *httpProbe) Baseline(ctx context.Context) error {
	if err := p.once(ctx); err != nil {
		return fmt.Errorf("service not healthy before the fault (%s): %v", p.c.URL, err)
	}
	return nil
}

func (p *httpProbe) Poll(ctx context.Context, _ time.Time) Result {
	if err := p.once(ctx); err != nil {
		p.streak, p.degraded, p.lastErr = 0, true, err.Error()
		return Result{Detail: "unhealthy: " + err.Error()}
	}
	p.streak++
	if p.streak < p.c.Consecutive {
		return Result{Detail: fmt.Sprintf("%d/%d healthy responses", p.streak, p.c.Consecutive)}
	}
	if p.degraded {
		return Result{Done: true, Detail: fmt.Sprintf("recovered (%d healthy in a row; last error: %s)", p.streak, p.lastErr)}
	}
	return Result{Done: true, Detail: fmt.Sprintf("no degradation observed (%d healthy in a row)", p.streak)}
}
