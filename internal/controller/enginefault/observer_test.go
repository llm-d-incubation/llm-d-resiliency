// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//nolint:testpackage // The tests drive one read at a time.
package enginefault

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

// observingDriver serves the observation the test asks for, and counts its reads.
type observingDriver struct {
	reads int
	build func([]workload.Pod) engine.Observation
}

func (*observingDriver) Probe(context.Context, engine.Observation) error { return nil }

func (driver *observingDriver) Observe(_ context.Context, pods []workload.Pod) engine.Observation {
	driver.reads++
	return driver.build(pods)
}

func (*observingDriver) Apply(context.Context, engine.Observation, engine.Reconfig) ([]engine.Acceptance, error) {
	return nil, nil
}

func (*observingDriver) Verify(context.Context, engine.Observation, []engine.MemberID) error {
	return nil
}

func serving() engine.Observation {
	return engine.Observation{Members: []engine.Member{
		{Name: "dp0", PodIdentity: "a1", Port: 8000, Serving: true},
	}}
}

// observerFor builds an observer over fixed sets and collects what it reports and raises.
type collected struct {
	reports map[string]engine.Observation
	changes []string
}

func observerFor(driver engine.Driver, sets ...SetPods) (*Observer, *collected) {
	got := &collected{reports: map[string]engine.Observation{}}
	observer := &Observer{
		Driver:   driver,
		Sets:     func() []SetPods { return sets },
		Report:   func(set types.NamespacedName, o engine.Observation) { got.reports[set.Name] = o },
		Changed:  func(set types.NamespacedName) { got.changes = append(got.changes, set.Name) },
		Interval: time.Millisecond,
	}
	return observer, got
}

func set(name string) SetPods {
	return SetPods{Set: types.NamespacedName{Namespace: "llm-d", Name: name}, Pods: []workload.Pod{{Name: "pod-0", UID: "a1"}}}
}

func TestObserverReportsAndRaisesTheFirstRead(t *testing.T) {
	driver := &observingDriver{build: func([]workload.Pod) engine.Observation { return serving() }}
	observer, got := observerFor(driver, set("dsv4"))

	observer.read(context.Background(), map[types.NamespacedName]string{})

	if driver.reads != 1 {
		t.Fatalf("reads = %d, want 1", driver.reads)
	}
	if want := []string{"dsv4"}; !equal(got.changes, want) {
		t.Fatalf("changes = %v, want %v", got.changes, want)
	}
	members := got.reports["dsv4"].Members
	if len(members) != 1 || members[0].ID() != "dp0@a1" {
		t.Fatalf("reported %v, want the observation the driver built", members)
	}
}

func TestObserverReportsAgainWithoutRaisingAChange(t *testing.T) {
	driver := &observingDriver{build: func([]workload.Pod) engine.Observation { return serving() }}
	observer, got := observerFor(driver, set("dsv4"))
	last := map[types.NamespacedName]string{}

	observer.read(context.Background(), last)
	observer.read(context.Background(), last)

	if driver.reads != 2 {
		t.Fatalf("reads = %d, want 2", driver.reads)
	}
	if want := []string{"dsv4"}; !equal(got.changes, want) {
		t.Fatalf("changes = %v, want %v: an unchanged set must not raise another change", got.changes, want)
	}
}

func TestObserverRaisesAChangeWhenAMemberStateChanges(t *testing.T) {
	reads := 0
	driver := &observingDriver{build: func([]workload.Pod) engine.Observation {
		reads++
		if reads == 1 {
			return serving()
		}
		return engine.Observation{Members: []engine.Member{{Name: "dp0", PodIdentity: "a1", Terminal: true, Detail: "dead"}}}
	}}
	observer, got := observerFor(driver, set("dsv4"))
	last := map[types.NamespacedName]string{}

	observer.read(context.Background(), last)
	observer.read(context.Background(), last)

	if want := []string{"dsv4", "dsv4"}; !equal(got.changes, want) {
		t.Fatalf("changes = %v, want %v", got.changes, want)
	}
	if !got.reports["dsv4"].Members[0].Terminal {
		t.Fatalf("the last report must be the last observation")
	}
}

func TestObserverRaisesAChangeWhenOnlyTheDetailChanges(t *testing.T) {
	reads := 0
	driver := &observingDriver{build: func([]workload.Pod) engine.Observation {
		reads++
		detail := "unhealthy: mask=[3]"
		if reads > 1 {
			detail = "unhealthy: mask=[5]"
		}
		return engine.Observation{Members: []engine.Member{{Name: "dp0", PodIdentity: "a1", Detail: detail}}}
	}}
	observer, got := observerFor(driver, set("dsv4"))
	last := map[types.NamespacedName]string{}

	observer.read(context.Background(), last)
	observer.read(context.Background(), last)

	if want := []string{"dsv4", "dsv4"}; !equal(got.changes, want) {
		t.Fatalf("changes = %v, want %v: the engine's fault detail is part of the fingerprint", got.changes, want)
	}
}

func TestObserverTracksEachSetApart(t *testing.T) {
	reads := map[string]int{}
	driver := &observingDriver{build: func(pods []workload.Pod) engine.Observation {
		reads[pods[0].Name]++
		if pods[0].Name == "pod-1" && reads["pod-1"] > 1 {
			return engine.Observation{Members: []engine.Member{{Name: "dp0", PodIdentity: "b1", Terminal: true}}}
		}
		return engine.Observation{Members: []engine.Member{{Name: "dp0", PodIdentity: "a1", Serving: true}}}
	}}
	first := set("dsv4")
	second := SetPods{Set: types.NamespacedName{Namespace: "llm-d", Name: "dsv4-prefill"}, Pods: []workload.Pod{{Name: "pod-1"}}}
	observer, got := observerFor(driver, first, second)
	last := map[types.NamespacedName]string{}

	observer.read(context.Background(), last)
	observer.read(context.Background(), last)

	if want := []string{"dsv4", "dsv4-prefill", "dsv4-prefill"}; !equal(got.changes, want) {
		t.Fatalf("changes = %v, want %v", got.changes, want)
	}
}

func TestObserverForgetsASetThatLeaves(t *testing.T) {
	driver := &observingDriver{build: func([]workload.Pod) engine.Observation { return serving() }}
	first, second := set("dsv4"), set("dsv4-prefill")
	sets := []SetPods{first, second}
	observer := &Observer{
		Driver:   driver,
		Sets:     func() []SetPods { return sets },
		Report:   func(types.NamespacedName, engine.Observation) {},
		Changed:  func(types.NamespacedName) {},
		Interval: time.Millisecond,
	}
	var changes []string
	observer.Changed = func(set types.NamespacedName) { changes = append(changes, set.Name) }
	last := map[types.NamespacedName]string{}

	observer.read(context.Background(), last)
	sets = []SetPods{first}
	observer.read(context.Background(), last)
	sets = []SetPods{first, second}
	observer.read(context.Background(), last)

	if want := []string{"dsv4", "dsv4-prefill", "dsv4-prefill"}; !equal(changes, want) {
		t.Fatalf("changes = %v, want %v: a set that leaves and returns is read afresh", changes, want)
	}
}

func TestObserverRunStopsWithTheContext(t *testing.T) {
	driver := &observingDriver{build: func([]workload.Pod) engine.Observation { return serving() }}
	ctx, cancel := context.WithCancel(context.Background())
	reported := make(chan struct{}, 1)
	observer := &Observer{
		Driver: driver,
		Sets:   func() []SetPods { return []SetPods{set("dsv4")} },
		Report: func(types.NamespacedName, engine.Observation) {
			select {
			case reported <- struct{}{}:
			default:
			}
		},
		Changed:  func(types.NamespacedName) {},
		Interval: time.Millisecond,
	}

	done := make(chan error, 1)
	go func() { done <- observer.Run(ctx) }()
	select {
	case <-reported:
	case <-time.After(5 * time.Second):
		t.Fatal("the observer never reported")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the context ended")
	}
}

func equal(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
