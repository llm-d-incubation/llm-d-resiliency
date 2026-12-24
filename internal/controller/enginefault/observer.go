// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

// SetPods is one enrolled set with the Pods the workload reported for it.
type SetPods struct {
	Set  types.NamespacedName
	Pods []workload.Pod
}

// Observer reads every member of every set on its own schedule. It is the only reader of member state: a
// reconcile takes the last report instead of reading the engine. See docs/design/namespaced-controller.md.
type Observer struct {
	Driver   engine.Driver
	Sets     func() []SetPods
	Report   func(types.NamespacedName, engine.Observation)
	Changed  func(types.NamespacedName)
	Interval time.Duration
}

// Run reads every set once immediately and then on every interval until the context ends.
func (observer *Observer) Run(ctx context.Context) error {
	if observer.Interval <= 0 {
		observer.Interval = time.Second
	}
	last := map[types.NamespacedName]string{}
	observer.read(ctx, last)
	ticker := time.NewTicker(observer.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			observer.read(ctx, last)
		}
	}
}

// read reports every enrolled set, and raises a change for each set whose members differ from the last read.
func (observer *Observer) read(ctx context.Context, last map[types.NamespacedName]string) {
	sets := observer.Sets()
	current := make(map[types.NamespacedName]string, len(sets))
	for _, set := range sets {
		if ctx.Err() != nil {
			return
		}
		observation := observer.Driver.Observe(ctx, set.Pods)
		fingerprint := members(observation)
		before, read := last[set.Set]
		current[set.Set] = fingerprint
		observer.Report(set.Set, observation)
		if !read || before != fingerprint {
			observer.Changed(set.Set)
		}
	}
	clear(last)
	maps.Copy(last, current)
}

// members is the fingerprint of an observation: every member's identity, port, state and detail, sorted.
func members(observation engine.Observation) string {
	lines := make([]string, 0, len(observation.Members))
	for index := range observation.Members {
		member := &observation.Members[index]
		lines = append(lines, fmt.Sprintf("%s %d %t %t %t %t %s", member.ID(), member.Port,
			member.Serving, member.Terminal, member.Unknown, member.Joinable, member.Detail))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}
