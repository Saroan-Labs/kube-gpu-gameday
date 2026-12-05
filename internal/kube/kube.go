// Package kube is the small slice of the Kubernetes API the game day needs:
// read a node, list pods, exec into a pod and read pod logs. The live
// implementation shells out to kubectl (so any auth that works for kubectl
// works here) and always pins an explicit context.
package kube

import (
	"context"
	"time"
)

// Taint is a node taint.
type Taint struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Effect string `json:"effect"`
}

// Condition is a node condition.
type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// Node is the part of a Node the checks read.
type Node struct {
	Name          string
	Labels        map[string]string
	Unschedulable bool
	Taints        []Taint
	Conditions    []Condition
	Allocatable   map[string]string
}

// Condition returns the condition of the given type, if present.
func (n Node) Condition(t string) (Condition, bool) {
	for _, c := range n.Conditions {
		if c.Type == t {
			return c, true
		}
	}
	return Condition{}, false
}

// HasTaint reports whether the node carries a taint with this key.
func (n Node) HasTaint(key string) bool {
	for _, t := range n.Taints {
		if t.Key == key {
			return true
		}
	}
	return false
}

// Pod is the part of a Pod the checks read.
type Pod struct {
	Namespace  string
	Name       string
	NodeName   string
	Phase      string
	Ready      bool
	Created    time.Time
	Deleting   bool
	OwnerKinds []string
}

// Terminated reports whether the pod has finished (it no longer holds the node).
func (p Pod) Terminated() bool { return p.Phase == "Succeeded" || p.Phase == "Failed" }

// Cluster is what the runner, probes and injectors need from Kubernetes.
type Cluster interface {
	// Context is the kubeconfig context every call is pinned to.
	Context() string
	GetNode(ctx context.Context, name string) (Node, error)
	// ListPods lists pods in namespace ("" = all namespaces) matching the
	// label selector ("" = all) and, if nodeName is set, scheduled on it.
	ListPods(ctx context.Context, namespace, selector, nodeName string) ([]Pod, error)
	Exec(ctx context.Context, namespace, pod, container string, cmd []string) (string, error)
	Logs(ctx context.Context, namespace, pod, container string, since time.Time) (string, error)
}
