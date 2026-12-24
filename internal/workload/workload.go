// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

// Package workload owns the group's Pods. See docs/components/workloads/index.md.
package workload

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// Source is one object kind a change to which can matter to a set. The controller matches the object's labels
// against each set's selector, so the plugin names no target and no key.
type Source struct {
	Object    client.Object
	Predicate predicate.Predicate
}

type Workload interface {
	Discover(ctx context.Context) (Discovery, error)
	Reset(ctx context.Context, pods []PodRef) error
	ResetAll(ctx context.Context, pods []PodRef) error
	Release(ctx context.Context, pods []PodRef) error
	SetActivePorts(ctx context.Context, pod PodRef, ports []int) error
}

var (
	ErrUnsupported = errors.New("unsupported")
	// ErrNoTarget reports that the selector matched no workload object.
	ErrNoTarget = errors.New("no workload object matches the selector")
	// ErrAmbiguousTarget reports that the selector matched more than one.
	ErrAmbiguousTarget = errors.New("several workload objects match the selector")
)

// GroupOptions is what a plugin needs to find one target: the namespace it lives in and the labels it carries.
type GroupOptions struct {
	Namespace string
	Selector  labels.Selector
}

// Target is the workload object a set enrols.
type Target struct {
	Name string
	UID  string
}

// Discovery is one read of the target: the object, and every replica it runs.
type Discovery struct {
	Target Target
	Groups []Group
}

type Group struct {
	Index           int32
	Pods            []Pod
	Recreating      bool
	RecreateStopped bool
}

type Pod struct {
	Name     string
	UID      string
	IP       string
	Index    int
	Identity string
	Node     string
	State    PodState
	// ActivePorts is the routing annotation's port list as Discover read it. ActivePortsSet is false
	// when the annotation was absent or could not be parsed.
	ActivePorts    []int
	ActivePortsSet bool
}

type PodState string

const (
	PodStarting    PodState = "Starting"
	PodReady       PodState = "Ready"
	PodTerminating PodState = "Terminating"
)

type PodRef struct {
	Name string
	UID  string
}
