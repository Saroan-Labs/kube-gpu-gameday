package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Runner runs a command and returns stdout. It is swappable for tests.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner runs a real process.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	var out, errb bytes.Buffer
	c := exec.CommandContext(ctx, name, args...)
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.Bytes(), fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), msg)
	}
	return out.Bytes(), nil
}

// Kubectl is the live Cluster. It refuses to exist without an explicit context.
type Kubectl struct {
	kubeconfig string
	kctx       string
	run        Runner
}

// ErrNoContext is returned when no explicit kubeconfig context is given.
var ErrNoContext = errors.New("an explicit --context is required for live runs (the default context is never used)")

// NewKubectl returns a kubectl-backed Cluster pinned to kctx.
func NewKubectl(kubeconfig, kctx string, run Runner) (*Kubectl, error) {
	if strings.TrimSpace(kctx) == "" {
		return nil, ErrNoContext
	}
	if run == nil {
		run = ExecRunner
	}
	return &Kubectl{kubeconfig: kubeconfig, kctx: kctx, run: run}, nil
}

// Context implements Cluster.
func (k *Kubectl) Context() string { return k.kctx }

func (k *Kubectl) base() []string {
	a := []string{"--context", k.kctx}
	if k.kubeconfig != "" {
		a = append(a, "--kubeconfig", k.kubeconfig)
	}
	return a
}

func (k *Kubectl) kubectl(ctx context.Context, args ...string) ([]byte, error) {
	return k.run(ctx, "kubectl", append(k.base(), args...)...)
}

type metaJSON struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	Labels            map[string]string `json:"labels"`
	CreationTimestamp time.Time         `json:"creationTimestamp"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	OwnerReferences   []struct {
		Kind string `json:"kind"`
	} `json:"ownerReferences"`
}

type nodeJSON struct {
	Metadata metaJSON `json:"metadata"`
	Spec     struct {
		Unschedulable bool    `json:"unschedulable"`
		Taints        []Taint `json:"taints"`
	} `json:"spec"`
	Status struct {
		Conditions  []Condition       `json:"conditions"`
		Allocatable map[string]string `json:"allocatable"`
	} `json:"status"`
}

type podJSON struct {
	Metadata metaJSON `json:"metadata"`
	Spec     struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase      string      `json:"phase"`
		Conditions []Condition `json:"conditions"`
	} `json:"status"`
}

// DecodeNode turns `kubectl get node -o json` output into a Node.
func DecodeNode(b []byte) (Node, error) {
	var n nodeJSON
	if err := json.Unmarshal(b, &n); err != nil {
		return Node{}, fmt.Errorf("decode node: %w", err)
	}
	return Node{
		Name:          n.Metadata.Name,
		Labels:        n.Metadata.Labels,
		Unschedulable: n.Spec.Unschedulable,
		Taints:        n.Spec.Taints,
		Conditions:    n.Status.Conditions,
		Allocatable:   n.Status.Allocatable,
	}, nil
}

// DecodePods turns `kubectl get pods -o json` output into Pods.
func DecodePods(b []byte) ([]Pod, error) {
	var list struct {
		Items []podJSON `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("decode pods: %w", err)
	}
	out := make([]Pod, 0, len(list.Items))
	for _, p := range list.Items {
		pod := Pod{
			Namespace: p.Metadata.Namespace,
			Name:      p.Metadata.Name,
			NodeName:  p.Spec.NodeName,
			Phase:     p.Status.Phase,
			Created:   p.Metadata.CreationTimestamp,
			Deleting:  p.Metadata.DeletionTimestamp != nil,
		}
		for _, c := range p.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				pod.Ready = true
			}
		}
		for _, o := range p.Metadata.OwnerReferences {
			pod.OwnerKinds = append(pod.OwnerKinds, o.Kind)
		}
		out = append(out, pod)
	}
	return out, nil
}

// GetNode implements Cluster.
func (k *Kubectl) GetNode(ctx context.Context, name string) (Node, error) {
	b, err := k.kubectl(ctx, "get", "node", name, "-o", "json")
	if err != nil {
		return Node{}, err
	}
	return DecodeNode(b)
}

// ListPods implements Cluster.
func (k *Kubectl) ListPods(ctx context.Context, namespace, selector, nodeName string) ([]Pod, error) {
	args := []string{"get", "pods", "-o", "json"}
	if namespace == "" {
		args = append(args, "--all-namespaces")
	} else {
		args = append(args, "-n", namespace)
	}
	if selector != "" {
		args = append(args, "-l", selector)
	}
	if nodeName != "" {
		args = append(args, "--field-selector", "spec.nodeName="+nodeName)
	}
	b, err := k.kubectl(ctx, args...)
	if err != nil {
		return nil, err
	}
	return DecodePods(b)
}

// ExecArgs is the kubectl argument list for an exec (exported for dry runs).
func ExecArgs(kctx, kubeconfig, namespace, pod, container string, cmd []string) []string {
	a := []string{"--context", kctx}
	if kubeconfig != "" {
		a = append(a, "--kubeconfig", kubeconfig)
	}
	a = append(a, "exec", "-n", namespace, pod)
	if container != "" {
		a = append(a, "-c", container)
	}
	return append(append(a, "--"), cmd...)
}

// Exec implements Cluster.
func (k *Kubectl) Exec(ctx context.Context, namespace, pod, container string, cmd []string) (string, error) {
	b, err := k.run(ctx, "kubectl", ExecArgs(k.kctx, k.kubeconfig, namespace, pod, container, cmd)...)
	return string(b), err
}

// Logs implements Cluster.
func (k *Kubectl) Logs(ctx context.Context, namespace, pod, container string, since time.Time) (string, error) {
	args := []string{"logs", "-n", namespace, pod}
	if container != "" {
		args = append(args, "-c", container)
	}
	if !since.IsZero() {
		args = append(args, "--since-time", since.UTC().Format(time.RFC3339))
	}
	b, err := k.kubectl(ctx, args...)
	return string(b), err
}
