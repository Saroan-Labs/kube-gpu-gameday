// Package scenario reads and validates game-day scenario files.
//
// A scenario says which node gets which GPU fault, how to inject it (through
// an existing injector: NVIDIA Mokka's nvml-mock-ctl, DCGM's dcgmi, or a human),
// and which recovery steps to time against which targets.
package scenario

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// APIVersion is the only scenario format this build reads.
const APIVersion = "kube-gpu-gameday/v1"

// Duration is a time.Duration written as "90s", "5m" or a number of seconds.
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil {
		*d = Duration(time.Duration(secs * float64(time.Second)))
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: bad duration %q (use e.g. 90s, 5m)", n.Line, s)
	}
	*d = Duration(v)
	return nil
}

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Scenario is one game-day experiment.
type Scenario struct {
	APIVersion  string    `yaml:"apiVersion"`
	Name        string    `yaml:"name"`
	Description string    `yaml:"description"`
	Target      Target    `yaml:"target"`
	Workload    *Workload `yaml:"workload"`
	Inject      Inject    `yaml:"inject"`
	Baseline    *bool     `yaml:"baseline"` // default true
	Checks      []Check   `yaml:"checks"`
	AfterRevert []Check   `yaml:"afterRevert"`
	Settings    Settings  `yaml:"settings"`
}

// Target is the node (and GPU) that receives the fault.
type Target struct {
	Node string `yaml:"node"`
	GPU  string `yaml:"gpu"` // index, "all" or a UUID; default "0"
}

// Workload is the GPU workload that should move off the faulted node.
type Workload struct {
	Namespace string `yaml:"namespace"`
	Selector  string `yaml:"selector"`
	MinReady  int    `yaml:"minReady"`
}

// Inject picks an injector backend.
type Inject struct {
	Backend string        `yaml:"backend"` // mokka | dcgmi | manual
	Mokka   *MokkaInject  `yaml:"mokka"`
	DCGMI   *DCGMIInject  `yaml:"dcgmi"`
	Manual  *ManualInject `yaml:"manual"`
}

// MokkaInject drives nvml-mock-ctl inside the nvml-mock DaemonSet pod on the
// target node (NVIDIA k8s-test-infra "Mokka").
type MokkaInject struct {
	Namespace   string `yaml:"namespace"`   // default "mokka"
	PodSelector string `yaml:"podSelector"` // default app.kubernetes.io/name=nvml-mock
	Container   string `yaml:"container"`
	// Command is "fail" (mode + optional xid) or "temp" (pin temperature).
	Command    string `yaml:"command"`
	Mode       string `yaml:"mode"` // lost | fallen_off_bus | ecc_uncorrectable
	XID        int    `yaml:"xid"`
	AfterCalls int    `yaml:"afterCalls"`
	TempC      int    `yaml:"tempC"`
	Revert     *bool  `yaml:"revert"` // default true
}

// DCGMIInject runs `dcgmi test --inject` on a real GPU node. Irreversible.
type DCGMIInject struct {
	Namespace string `yaml:"namespace"`
	// Pod already running on the target node with dcgmi and a route to the
	// node's nv-hostengine (e.g. host networking to localhost:5555).
	Pod       string `yaml:"pod"`
	Container string `yaml:"container"`
	GPUID     int    `yaml:"gpuID"`
	XID       int    `yaml:"xid"`
	FieldID   int    `yaml:"fieldID"` // default 230 (DCGM_FI_DEV_XID_ERRORS)
	// AllowLabel is key=value; the target node must carry it.
	AllowLabel string `yaml:"allowLabel"`
}

// ManualInject: a person injects the fault; the tool starts the stopwatch.
type ManualInject struct {
	Instructions string `yaml:"instructions"`
}

// Check types.
const (
	CheckDetected    = "detected"
	CheckCordoned    = "cordoned"
	CheckDrained     = "drained"
	CheckRescheduled = "rescheduled"
	CheckAlert       = "alert"
	CheckHTTP        = "http"
	CheckCommand     = "command"
	CheckLog         = "log"
	CheckUncordoned  = "uncordoned"
	CheckCleared     = "cleared"
)

var checkTypes = []string{CheckDetected, CheckCordoned, CheckDrained, CheckRescheduled, CheckAlert, CheckHTTP, CheckCommand, CheckLog, CheckUncordoned, CheckCleared}

// Check is one timed assertion.
type Check struct {
	Name     string   `yaml:"name"`
	Type     string   `yaml:"type"`
	Target   Duration `yaml:"target"`  // pass only if done within this
	Timeout  Duration `yaml:"timeout"` // stop waiting after this
	Required *bool    `yaml:"required"`
	After    string   `yaml:"after"` // start polling only once this check passed
	Hint     string   `yaml:"hint"`  // fix suggestion shown when it fails

	// detected / cleared
	Signals *Signals `yaml:"signals"`

	// alert
	Alertmanager string            `yaml:"alertmanager"`
	Alertname    string            `yaml:"alertname"`
	Matchers     map[string]string `yaml:"matchers"`
	Receiver     string            `yaml:"receiver"`

	// http
	URL          string   `yaml:"url"`
	ExpectStatus int      `yaml:"expectStatus"`
	MaxLatency   Duration `yaml:"maxLatency"`
	Consecutive  int      `yaml:"consecutive"`

	// command
	Command []string `yaml:"command"`

	// log
	Namespace string `yaml:"namespace"`
	Selector  string `yaml:"selector"`
	Container string `yaml:"container"`
	Pattern   string `yaml:"pattern"`
}

// IsRequired defaults to true.
func (c Check) IsRequired() bool { return c.Required == nil || *c.Required }

// Signals says what counts as "the platform noticed the fault" on the node.
// Any one signal is enough.
type Signals struct {
	// ConditionsTrue: node condition types that turn status=True on a fault
	// (NVSentinel names conditions after its checks, e.g. SysLogsXIDError).
	ConditionsTrue []string `yaml:"conditionsTrue"`
	// ConditionsFalse: types that turn status=False (e.g. EKS AcceleratedHardwareReady).
	ConditionsFalse []string `yaml:"conditionsFalse"`
	Taints          []string `yaml:"taints"` // taint keys
	Labels          []string `yaml:"labels"` // label keys (or key=value)
	// AllocatableDrop: an extended resource whose allocatable count falls
	// below its pre-fault value (device plugin marked a GPU unhealthy).
	AllocatableDrop string `yaml:"allocatableDrop"`
}

// Empty reports whether no signal is configured.
func (s *Signals) Empty() bool {
	return s == nil || (len(s.ConditionsTrue) == 0 && len(s.ConditionsFalse) == 0 && len(s.Taints) == 0 && len(s.Labels) == 0 && s.AllocatableDrop == "")
}

// Settings are run-wide knobs.
type Settings struct {
	PollInterval   Duration `yaml:"pollInterval"`   // default 2s
	DefaultTimeout Duration `yaml:"defaultTimeout"` // default 10m
}

// DefaultSignals are the fault signals checked when a detected/cleared check
// gives none. NVSentinel condition names come from its docs; the taint key is
// the example in NVSentinel's fault-quarantine docs (rule sets choose their own).
func DefaultSignals() *Signals {
	return &Signals{
		ConditionsTrue:  []string{"SysLogsXIDError", "SysLogsGPUFallenOff", "GpuThermalMarginWatch"},
		ConditionsFalse: []string{"AcceleratedHardwareReady"},
		Taints:          []string{"nvidia.com/gpu-error"},
		Labels:          []string{"k8saas.nvidia.com/cordon-reason"},
		AllocatableDrop: "nvidia.com/gpu",
	}
}

// Load reads and validates a scenario file.
func Load(path string) (*Scenario, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(bytes.NewReader(b))
}

// Parse decodes (strictly: unknown fields are errors) and validates.
func Parse(r io.Reader) (*Scenario, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var s Scenario
	if err := dec.Decode(&s); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("empty scenario")
		}
		return nil, fmt.Errorf("parse scenario: %w", err)
	}
	s.defaults()
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

func (s *Scenario) defaults() {
	if s.Target.GPU == "" {
		s.Target.GPU = "0"
	}
	if s.Settings.PollInterval == 0 {
		s.Settings.PollInterval = Duration(2 * time.Second)
	}
	if s.Settings.DefaultTimeout == 0 {
		s.Settings.DefaultTimeout = Duration(10 * time.Minute)
	}
	if s.Workload != nil && s.Workload.MinReady == 0 {
		s.Workload.MinReady = 1
	}
	if m := s.Inject.Mokka; m != nil {
		if m.Namespace == "" {
			m.Namespace = "mokka"
		}
		if m.PodSelector == "" {
			m.PodSelector = "app.kubernetes.io/name=nvml-mock"
		}
		if m.Command == "" {
			m.Command = "fail"
		}
	}
	if d := s.Inject.DCGMI; d != nil && d.FieldID == 0 {
		d.FieldID = 230
	}
	for _, list := range [][]Check{s.Checks, s.AfterRevert} {
		for i := range list {
			c := &list[i]
			if c.Name == "" {
				c.Name = c.Type
			}
			if c.Timeout == 0 {
				c.Timeout = s.Settings.DefaultTimeout
			}
			if (c.Type == CheckDetected || c.Type == CheckCleared) && c.Signals.Empty() {
				c.Signals = DefaultSignals()
			}
			if c.Type == CheckHTTP {
				if c.ExpectStatus == 0 {
					c.ExpectStatus = 200
				}
				if c.Consecutive == 0 {
					c.Consecutive = 3
				}
			}
		}
	}
}

// RevertEnabled reports whether the injector should undo the fault after the
// fault-phase checks.
func (s *Scenario) RevertEnabled() bool {
	return s.Inject.Backend == "mokka" && (s.Inject.Mokka.Revert == nil || *s.Inject.Mokka.Revert)
}

var (
	gpuTarget = regexp.MustCompile(`^(all|\d+|GPU-[0-9a-fA-F-]+)$`)
	mokkaMode = map[string]bool{"lost": true, "fallen_off_bus": true, "ecc_uncorrectable": true}
)

// Validate returns every problem it finds, joined.
func (s *Scenario) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }

	if s.APIVersion != APIVersion {
		add("apiVersion must be %q", APIVersion)
	}
	if s.Name == "" {
		add("name is required")
	}
	if s.Target.Node == "" {
		add("target.node is required")
	}
	if !gpuTarget.MatchString(s.Target.GPU) {
		add("target.gpu must be an index, \"all\" or a GPU UUID")
	}
	if s.Workload != nil && s.Workload.Selector == "" {
		add("workload.selector is required when workload is set")
	}

	switch s.Inject.Backend {
	case "mokka":
		m := s.Inject.Mokka
		if m == nil {
			add("inject.mokka is required for backend mokka")
			break
		}
		switch m.Command {
		case "fail":
			if !mokkaMode[m.Mode] {
				add("inject.mokka.mode must be lost, fallen_off_bus or ecc_uncorrectable")
			}
		case "temp":
			if m.TempC <= 0 || m.TempC > 200 {
				add("inject.mokka.tempC must be 1-200")
			}
		default:
			add("inject.mokka.command must be fail or temp")
		}
		if m.XID < 0 || m.AfterCalls < 0 {
			add("inject.mokka.xid and afterCalls must not be negative")
		}
	case "dcgmi":
		d := s.Inject.DCGMI
		if d == nil {
			add("inject.dcgmi is required for backend dcgmi")
			break
		}
		if d.Namespace == "" || d.Pod == "" {
			add("inject.dcgmi.namespace and pod are required (a pod on the target node that runs dcgmi)")
		}
		if d.XID <= 0 {
			add("inject.dcgmi.xid is required")
		}
		if k, v, ok := strings.Cut(d.AllowLabel, "="); !ok || k == "" || v == "" {
			add("inject.dcgmi.allowLabel (key=value) is required: the node must opt in to irreversible injection")
		}
		if s.Target.GPU == "all" || strings.HasPrefix(s.Target.GPU, "GPU-") {
			add("backend dcgmi takes one GPU: set inject.dcgmi.gpuID")
		}
	case "manual":
	default:
		add("inject.backend must be mokka, dcgmi or manual")
	}

	if len(s.Checks) == 0 {
		add("at least one check is required")
	}
	if len(s.AfterRevert) > 0 && !s.RevertEnabled() {
		add("afterRevert checks need an injector that can revert (mokka with revert: true)")
	}
	seen := map[string]bool{}
	for phase, list := range map[string][]Check{"checks": s.Checks, "afterRevert": s.AfterRevert} {
		for i, c := range list {
			where := fmt.Sprintf("%s[%d] (%s)", phase, i, c.Name)
			if seen[c.Name] {
				add("%s: duplicate check name", where)
			}
			seen[c.Name] = true
			if !contains(checkTypes, c.Type) {
				add("%s: type must be one of %s", where, strings.Join(checkTypes, ", "))
			}
			if c.Target < 0 || c.Timeout < 0 {
				add("%s: target and timeout must not be negative", where)
			}
			if c.Target > c.Timeout {
				add("%s: target (%s) is longer than timeout (%s)", where, c.Target.D(), c.Timeout.D())
			}
			switch c.Type {
			case CheckDrained, CheckRescheduled:
				if s.Workload == nil {
					add("%s: needs a workload", where)
				}
			case CheckAlert:
				if c.Alertmanager == "" || c.Alertname == "" {
					add("%s: alertmanager URL and alertname are required", where)
				}
			case CheckHTTP:
				if !strings.HasPrefix(c.URL, "http://") && !strings.HasPrefix(c.URL, "https://") {
					add("%s: url must be http(s)", where)
				}
			case CheckCommand:
				if len(c.Command) == 0 {
					add("%s: command is required", where)
				}
			case CheckLog:
				if c.Namespace == "" || c.Selector == "" || c.Pattern == "" {
					add("%s: namespace, selector and pattern are required", where)
				} else if _, err := regexp.Compile(c.Pattern); err != nil {
					add("%s: bad pattern: %v", where, err)
				}
			}
		}
	}
	for phase, list := range map[string][]Check{"checks": s.Checks, "afterRevert": s.AfterRevert} {
		names := map[string]bool{}
		for _, c := range list {
			names[c.Name] = true
		}
		for _, c := range list {
			if c.After != "" && (!names[c.After] || c.After == c.Name) {
				add("%s (%s): after %q must name another check in the same list", phase, c.Name, c.After)
			}
		}
	}
	if cyc := cycle(s.Checks); cyc != "" {
		add("checks: 'after' cycle through %s", cyc)
	}
	if cyc := cycle(s.AfterRevert); cyc != "" {
		add("afterRevert: 'after' cycle through %s", cyc)
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid scenario:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

func cycle(list []Check) string {
	after := map[string]string{}
	for _, c := range list {
		after[c.Name] = c.After
	}
	for _, c := range list {
		seen := map[string]bool{}
		for n := c.Name; n != ""; n = after[n] {
			if seen[n] {
				return n
			}
			seen[n] = true
		}
	}
	return ""
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
