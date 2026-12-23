// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/go-logr/logr"

	"github.com/llm-d/llm-d-resiliency-operator/internal/controller/enginefault"
	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/telemetry"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

// growingGroup models a group whose Pods change between polls. Reset removes the Pod, as the workload's
// controller would once it recreates it.
type growingGroup struct {
	workload.Workload
	pods     []workload.Pod
	reset    []workload.PodRef
	resetAll []workload.PodRef
}

func (wl *growingGroup) Discover(context.Context) (workload.Group, error) {
	return workload.Group{Pods: slices.Clone(wl.pods)}, nil
}

func (wl *growingGroup) Reset(_ context.Context, pods []workload.PodRef) error {
	wl.reset = append(wl.reset, pods...)
	for _, ref := range pods {
		wl.pods = slices.DeleteFunc(wl.pods, func(pod workload.Pod) bool { return pod.UID == ref.UID })
	}
	return nil
}

func (wl *growingGroup) ResetAll(_ context.Context, pods []workload.PodRef) error {
	wl.resetAll = append(wl.resetAll, pods...)
	return nil
}

func (wl *growingGroup) Release(context.Context, []workload.PodRef) error { return nil }

func (wl *growingGroup) SetActivePorts(_ context.Context, pod workload.PodRef, ports []int) error {
	for index := range wl.pods {
		if wl.pods[index].UID == pod.UID {
			wl.pods[index].ActivePorts = slices.Clone(ports)
			wl.pods[index].ActivePortsSet = true
		}
	}
	return nil
}

// scriptedEngine returns the observation and the progress the test sets, and records every call.
type scriptedEngine struct {
	engine.Engine
	obs       engine.Observation
	progress  engine.ProgressState
	planCalls int
	applied   []engine.Reconfig
	verified  [][]engine.MemberID
}

func (eng *scriptedEngine) Capabilities() engine.Capabilities { return engine.Capabilities{Grow: true} }

func (eng *scriptedEngine) Observe(context.Context, []workload.Pod) engine.Observation {
	return eng.obs
}

func (eng *scriptedEngine) Probe(context.Context, engine.Observation) error { return nil }

func (eng *scriptedEngine) Plan(obs engine.Observation, admitted, candidates []engine.MemberID) engine.Plan {
	eng.planCalls++
	var alive, dead []engine.MemberID
	for _, id := range admitted {
		if terminal(obs, id) {
			dead = append(dead, id)
		} else {
			alive = append(alive, id)
		}
	}
	switch {
	case len(dead) == 0 && len(candidates) == 0:
		return engine.Plan{Kind: engine.Healthy, Reason: "all serve"}
	case len(alive) == 0:
		return engine.Plan{Kind: engine.Unrecoverable, Reason: "nothing serves"}
	case len(dead) > 0:
		return engine.Plan{Kind: engine.Change, Participants: alive, Remove: dead, Reason: "remove dead"}
	}
	return engine.Plan{Kind: engine.Change, Participants: alive, Add: candidates, Reason: "admit candidate"}
}

//nolint:gocritic // The interface passes the reconfig by value.
func (eng *scriptedEngine) Apply(
	_ context.Context, _ engine.Observation, reconfig engine.Reconfig,
) ([]engine.Acceptance, error) {
	eng.applied = append(eng.applied, reconfig)
	acceptances := make([]engine.Acceptance, 0, len(reconfig.Participants)+len(reconfig.Add))
	for _, id := range slices.Concat(reconfig.Participants, reconfig.Add) {
		acceptances = append(acceptances, engine.Acceptance{Member: id, Accepted: true})
	}
	return acceptances, nil
}

func (eng *scriptedEngine) Verify(_ context.Context, _ engine.Observation, members []engine.MemberID) error {
	eng.verified = append(eng.verified, slices.Clone(members))
	return nil
}

func (eng *scriptedEngine) Progress(engine.Observation, engine.Reconfig) engine.Progress {
	return engine.Progress{State: eng.progress, Reason: "scripted"}
}

func terminal(obs engine.Observation, id engine.MemberID) bool {
	for index := range obs.Members {
		if obs.Members[index].ID() == id {
			return obs.Members[index].Terminal
		}
	}
	return false
}

func member(pod string, serving bool) engine.Member {
	return engine.Member{
		Pod: workload.PodRef{Name: pod, UID: "u" + pod[1:]}, PodIdentity: pod, Name: "m" + pod[1:], Serving: serving,
	}
}

func TestSecondFailureWhileAdmissionPending(t *testing.T) {
	t.Skip("issue #62: the controller does not consult the policy while an admission is pending")
	wl := &growingGroup{pods: []workload.Pod{
		{Name: "p0", UID: "u0", Identity: "p0", State: workload.PodReady},
		{Name: "p1", UID: "u1", Identity: "p1", State: workload.PodReady},
	}}
	eng := &scriptedEngine{progress: engine.Running}
	eng.obs = engine.Observation{Members: []engine.Member{member("p0", true), member("p1", true)}}
	store := &memoryStore{}
	config := enginefault.Defaults()
	config.PollInterval = 0
	fsm, err := enginefault.New(t.Context(), wl, eng, store, telemetry.New(logr.Discard(), 0), config)
	if err != nil {
		t.Fatal(err)
	}
	step := func() {
		t.Helper()
		if err := fsm.Step(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	record := func() enginefault.Record {
		t.Helper()
		var saved enginefault.Record
		if err := json.Unmarshal(store.data, &saved); err != nil {
			t.Fatal(err)
		}
		return saved
	}

	step() // starting admits m0 and m1
	if got := record().Phase; got != enginefault.Serving {
		t.Fatalf("phase %s, want serving", got)
	}

	// A replacement Pod appears and its member can join.
	wl.pods = append(wl.pods, workload.Pod{Name: "p2", UID: "u2", Identity: "p2", State: workload.PodReady})
	joiner := member("p2", false)
	joiner.Joinable = true
	eng.obs.Members = append(eng.obs.Members, joiner)
	step()
	if len(eng.applied) != 1 || !slices.Equal(eng.applied[0].Add, []engine.MemberID{"m2@p2"}) {
		t.Fatalf("applied %+v, want one admission of m2@p2", eng.applied)
	}
	if got := record().Phase; got != enginefault.Serving {
		t.Fatalf("phase %s after the grow, want serving", got)
	}

	// A second admitted member fails while the admission is in flight. Issue #62: the plugin sees the
	// failure and the pending operation, and decides to defer the joiner.
	eng.obs.Members[1] = engine.Member{
		Pod: workload.PodRef{Name: "p1", UID: "u1"}, PodIdentity: "p1", Name: "m1", Terminal: true, Detail: "dead",
	}
	before := eng.planCalls
	step()
	if eng.planCalls == before {
		t.Fatalf("the policy was not asked for a plan while the admission of m2@p2 was in flight: "+
			"%d plan calls before the second failure, %d after. The plugin cannot see the failure of m1@p1 "+
			"or defer the joiner, which issue #62 requires.", before, eng.planCalls)
	}
	if len(eng.applied) != 1 {
		t.Fatalf("applied %+v while the admission was pending, want no second membership change",
			eng.applied[1:])
	}
	if len(wl.resetAll) > 0 {
		t.Fatalf("reset all %v while the admission could still settle", wl.resetAll)
	}

	// The admission settles, the joiner is verified, and the second fault is handled next.
	eng.obs.Members[2] = member("p2", true)
	eng.progress = engine.Succeeded
	step() // the join succeeds and m0, m1 and m2 are verified
	step() // the terminal m1 is a fault: entering recovering
	step() // the reconfig that removes m1
	if len(eng.applied) != 2 || !slices.Equal(eng.applied[1].Remove, []engine.MemberID{"m1@p1"}) {
		t.Fatalf("applied %+v, want a reconfig that removes m1@p1 after the admission settled", eng.applied)
	}
	step() // the removal succeeds

	saved := record()
	if got := saved.Members["m1@p1"]; got != enginefault.Excluded {
		t.Fatalf("m1@p1 is %q, want excluded", got)
	}
	for _, id := range []engine.MemberID{"m0@p0", "m2@p2"} {
		if got := saved.Members[id]; got != enginefault.Admitted {
			t.Fatalf("%s is %q, want admitted", id, got)
		}
	}
	if !slices.ContainsFunc(eng.verified, func(members []engine.MemberID) bool {
		return slices.Equal(members, []engine.MemberID{"m0@p0", "m2@p2"})
	}) {
		t.Fatalf("verified %v, want m0@p0 and m2@p2", eng.verified)
	}
	if len(wl.resetAll) > 0 {
		t.Fatalf("reset all %v, want the group kept", wl.resetAll)
	}
	step()
	step()
	if len(wl.resetAll) > 0 {
		t.Fatalf("reset all %v, want the group kept", wl.resetAll)
	}
}
