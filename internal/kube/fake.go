package kube

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory Cluster for tests and rehearsals. State can be mutated
// between polls with Update, and OnExec lets a test react to an injection.
type Fake struct {
	mu     sync.Mutex
	Ctx    string
	Nodes  map[string]Node
	Pods   []Pod
	Labels map[string]map[string]string // "ns/name" -> pod labels
	LogsBy map[string]string            // "ns/name" -> log text
	Execs  [][]string                   // recorded exec calls: ns, pod, container, cmd...
	OnExec func(f *Fake, cmd []string) (string, error)
	// Tick is called at the start of every GetNode and ListPods, so a test
	// can evolve state over time.
	Tick func(f *Fake)
}

// NewFake returns an empty fake pinned to context "fake".
func NewFake() *Fake {
	return &Fake{Ctx: "fake", Nodes: map[string]Node{}, Labels: map[string]map[string]string{}, LogsBy: map[string]string{}}
}

// Context implements Cluster.
func (f *Fake) Context() string { return f.Ctx }

// Update mutates the fake under its lock.
func (f *Fake) Update(fn func(f *Fake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// AddPod adds a pod with labels.
func (f *Fake) AddPod(p Pod, labels map[string]string) {
	f.Pods = append(f.Pods, p)
	f.Labels[p.Namespace+"/"+p.Name] = labels
}

// GetNode implements Cluster.
func (f *Fake) GetNode(_ context.Context, name string) (Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Tick != nil {
		f.Tick(f)
	}
	n, ok := f.Nodes[name]
	if !ok {
		return Node{}, fmt.Errorf("node %q not found", name)
	}
	return n, nil
}

// ListPods implements Cluster. Selectors support comma-separated k=v terms.
func (f *Fake) ListPods(_ context.Context, namespace, selector, nodeName string) ([]Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Tick != nil {
		f.Tick(f)
	}
	var out []Pod
	for _, p := range f.Pods {
		if namespace != "" && p.Namespace != namespace {
			continue
		}
		if nodeName != "" && p.NodeName != nodeName {
			continue
		}
		if !matches(f.Labels[p.Namespace+"/"+p.Name], selector) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func matches(labels map[string]string, selector string) bool {
	if selector == "" {
		return true
	}
	for _, term := range strings.Split(selector, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(term), "=")
		if !ok {
			if _, has := labels[k]; !has {
				return false
			}
			continue
		}
		if labels[k] != v {
			return false
		}
	}
	return true
}

// Exec implements Cluster.
func (f *Fake) Exec(_ context.Context, namespace, pod, container string, cmd []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Execs = append(f.Execs, append([]string{namespace, pod, container}, cmd...))
	if f.OnExec != nil {
		return f.OnExec(f, cmd)
	}
	return "", nil
}

// Logs implements Cluster.
func (f *Fake) Logs(_ context.Context, namespace, pod, _ string, _ time.Time) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.LogsBy[namespace+"/"+pod], nil
}
