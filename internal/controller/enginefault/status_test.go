// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//nolint:testpackage // The conversion is unexported.
package enginefault

import (
	"reflect"
	"testing"
	"time"

	irov1alpha1 "github.com/llm-d/llm-d-resiliency-operator/api/v1alpha1"
	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

func richRecord() *Record {
	since := time.Date(2026, 12, 14, 10, 0, 1, 0, time.UTC)
	sent := time.Date(2026, 12, 14, 10, 0, 8, 0, time.UTC)
	failed := time.Date(2026, 12, 14, 10, 0, 9, 0, time.UTC)
	opened := time.Date(2026, 12, 14, 10, 0, 5, 0, time.UTC)
	return &Record{
		Phase:                Recovering,
		Since:                since,
		Reason:               "remove dead dp3@identity-d1 (dead)",
		UnseenSince:          since.Add(time.Second),
		LastNoChangeReconfig: since.Add(2 * time.Second),
		VerifyFailedSince:    failed,
		Pods: map[string]PodRecord{
			"a1": {Name: "pod-0", Identity: "identity-a1"},
			"d1": {Name: "pod-3", Identity: "identity-d1", Removing: true},
		},
		Members: map[engine.MemberID]MemberState{
			"dp0@identity-a1": Admitted,
			"dp3@identity-d1": Excluded,
		},
		Reconfig: &engine.Reconfig{
			ID:           "iro-ft-7c1e",
			Participants: []engine.MemberID{"dp0@identity-a1"},
			Remove:       []engine.MemberID{"dp3@identity-d1"},
		},
		ReconfigSince: sent,
		Acceptances:   []engine.Acceptance{{Member: "dp0@identity-a1", Accepted: true}},
		Verifying:     []engine.MemberID{"dp0@identity-a1"},
		Incident: &Incident{
			ID:       "inc-7c1e",
			Opened:   opened,
			Cause:    "dp3 is dead",
			Affected: []engine.MemberID{"dp3@identity-d1"},
			Pods:     []workload.PodRef{{Name: "pod-3", UID: "d1"}},
			Nodes:    []string{"gpu-node-4"},
		},
		WouldDo: "reset all",
	}
}

func TestGroupStatusCarriesTheRecord(t *testing.T) {
	record := richRecord()
	status := groupStatus(2, record)

	if status.Index != 2 || status.Phase != irov1alpha1.PhaseRecovering || status.Reason != record.Reason {
		t.Fatalf("status = %+v, want the record's phase, reason and index", status)
	}
	if status.Since == nil || !status.Since.Time.Equal(record.Since) {
		t.Errorf("Since = %v, want %v", status.Since, record.Since)
	}
	if status.UnseenSince == nil || !status.UnseenSince.Time.Equal(record.UnseenSince) {
		t.Errorf("UnseenSince = %v, want %v", status.UnseenSince, record.UnseenSince)
	}
	if status.LastNoChangeReconfig == nil || !status.LastNoChangeReconfig.Time.Equal(record.LastNoChangeReconfig) {
		t.Errorf("LastNoChangeReconfig = %v, want %v", status.LastNoChangeReconfig, record.LastNoChangeReconfig)
	}
	if len(status.Pods) != 2 || status.Pods[1].UID != "d1" || status.Pods[1].Name != "pod-3" || !status.Pods[1].Removing {
		t.Errorf("Pods = %v, want both Pods in UID order with their removal marked", status.Pods)
	}
	if len(status.Members) != 2 || status.Members[0].ID != "dp0@identity-a1" ||
		status.Members[1].State != irov1alpha1.MemberExcluded {
		t.Errorf("Members = %v, want both members in ID order", status.Members)
	}
	if status.Plan == nil {
		t.Fatalf("no plan, want the request the record holds")
	}
	if status.Plan.ReconfigID != "iro-ft-7c1e" || status.Plan.Disposition != irov1alpha1.DispositionSent {
		t.Errorf("Plan = %+v, want the request and its disposition", status.Plan)
	}
	if len(status.Plan.Remove) != 1 || status.Plan.Remove[0] != "dp3@identity-d1" {
		t.Errorf("Plan.Remove = %v, want the record's reconfig", status.Plan.Remove)
	}
	if len(status.Plan.Acceptances) != 1 || !status.Plan.Acceptances[0].Accepted {
		t.Errorf("Plan.Acceptances = %v, want the saved acceptances", status.Plan.Acceptances)
	}
	if len(status.Plan.Verifying) != 1 || status.Plan.Verifying[0] != "dp0@identity-a1" {
		t.Errorf("Plan.Verifying = %v, want the members being checked", status.Plan.Verifying)
	}
	if status.Plan.VerifyFailedSince == nil || !status.Plan.VerifyFailedSince.Time.Equal(record.VerifyFailedSince) {
		t.Errorf("Plan.VerifyFailedSince = %v, want %v", status.Plan.VerifyFailedSince, record.VerifyFailedSince)
	}
	if status.Incident == nil || status.Incident.ID != "inc-7c1e" || len(status.Incident.Pods) != 1 {
		t.Errorf("Incident = %+v, want the open incident", status.Incident)
	}
}

// TestGroupRecordReadsTheStatusBack checks that the record survives the round trip, apart from the fields the
// API does not carry. Every entry below is a deliberate loss, and the comparison fails if a new field of Record
// is dropped without being named here.
func TestGroupRecordReadsTheStatusBack(t *testing.T) {
	before := richRecord()
	status := groupStatus(0, before)
	after := groupRecord(ptr(&status))

	// A dry run keeps its would-do in memory.
	before.WouldDo, after.WouldDo = "", ""
	// The UIDs of the incident's Pods are display: the status names them.
	before.Incident.Pods = []workload.PodRef{{Name: "pod-3"}}

	if !reflect.DeepEqual(before, after) {
		t.Fatalf("the record changed across the round trip:\nbefore: %+v\nafter:  %+v", before, after)
	}
}

func TestGroupRecordOfAnEmptyRecord(t *testing.T) {
	after := groupRecord(&irov1alpha1.GroupStatus{Phase: irov1alpha1.PhaseStarting})
	want := &Record{Phase: Starting, Pods: map[string]PodRecord{}, Members: map[engine.MemberID]MemberState{}}
	if !reflect.DeepEqual(after, want) {
		t.Fatalf("record = %+v, want an empty record in starting", after)
	}
}

func TestGroupStatusOfAHealthyGroup(t *testing.T) {
	status := groupStatus(0, &Record{
		Phase:   Serving,
		Pods:    map[string]PodRecord{"a1": {Name: "pod-0", Identity: "identity-a1"}},
		Members: map[engine.MemberID]MemberState{"dp0@identity-a1": Admitted},
	})
	if status.Plan != nil || status.Incident != nil {
		t.Fatalf("status = %+v, want no plan and no incident", status)
	}
	if status.Since != nil || status.UnseenSince != nil {
		t.Fatalf("status = %+v, want no zero times carried", status)
	}
}

func ptr(status *irov1alpha1.GroupStatus) *irov1alpha1.GroupStatus {
	return status
}

func TestGroupStatusCarriesAPlanWaitingOutTheWindow(t *testing.T) {
	since := time.Date(2026, 12, 14, 10, 0, 1, 0, time.UTC)
	record := &Record{
		Phase:     Recovering,
		Since:     since,
		Pods:      map[string]PodRecord{},
		Members:   map[engine.MemberID]MemberState{"dp3@identity-d1": Admitted},
		Plan:      &engine.Plan{Kind: engine.Change, Reason: "remove dead dp3", Remove: []engine.MemberID{"dp3@identity-d1"}},
		PlanSince: since,
	}
	status := groupStatus(0, record)
	if status.Plan == nil || status.Plan.Disposition != irov1alpha1.DispositionProposed {
		t.Fatalf("plan = %+v, want a proposed plan", status.Plan)
	}
	if status.Plan.FirstSeen == nil || !status.Plan.FirstSeen.Time.Equal(since) {
		t.Errorf("firstSeen = %v, want the first observation", status.Plan.FirstSeen)
	}

	back := groupRecord(ptr(&status))
	if back.Plan == nil || back.Plan.Kind != engine.Change || len(back.Plan.Remove) != 1 {
		t.Fatalf("plan = %+v, want the plan read back", back.Plan)
	}
	if !back.PlanSince.Equal(since) {
		t.Errorf("planSince = %v, want the first observation", back.PlanSince)
	}
}

func TestGroupStatusCarriesTheLastCall(t *testing.T) {
	started := time.Date(2026, 12, 14, 10, 0, 8, 0, time.UTC)
	record := &Record{
		Phase:    Recovering,
		Pods:     map[string]PodRecord{},
		Members:  map[engine.MemberID]MemberState{},
		LastCall: &CallRecord{Kind: CallApply, Started: started, Attempts: 2, Result: CallRetry, Message: "unreachable"},
	}
	status := groupStatus(0, record)
	if status.LastAction == nil || status.LastAction.Kind != irov1alpha1.ActionApply {
		t.Fatalf("lastAction = %+v, want the Apply the controller tried", status.LastAction)
	}
	if status.LastAction.Attempts != 2 || status.LastAction.Result != irov1alpha1.ResultRetrying {
		t.Errorf("lastAction = %+v, want two attempts and a retry in flight", status.LastAction)
	}

	back := groupRecord(ptr(&status))
	if back.LastCall == nil || back.LastCall.Result != CallRetry || back.LastCall.Attempts != 2 {
		t.Fatalf("last call = %+v, want it read back", back.LastCall)
	}
	if !back.LastCall.Started.Equal(started) {
		t.Errorf("started = %v, want %v", back.LastCall.Started, started)
	}
}
