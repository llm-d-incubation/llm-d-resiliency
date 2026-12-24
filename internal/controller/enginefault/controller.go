// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

// Package enginefault is the controller. See docs/components/controller.md.
package enginefault

import (
	"context"
	"time"

	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

type Controller interface {
	Reconcile(ctx context.Context, group *workload.Group, observation engine.Observation) error
}

type Config struct {
	PollInterval     time.Duration
	DiagnosisTimeout time.Duration
	ApplyTimeout     time.Duration
	VerifyTimeout    time.Duration
	UnseenTimeout    time.Duration
	FlapWindow       time.Duration
	ConfirmWindow    time.Duration
	MaxAttempts      int32
	CapacityRestore  CapacityRestore
	// ReconcileAfter is how long a set waits before it is reconciled again when nothing was scheduled.
	ReconcileAfter time.Duration
	// DryRun decides as usual but only records what it would do. See docs/components/controller.md#dry-run.
	DryRun bool
}

type CapacityRestore string

const (
	RestoreResetPod CapacityRestore = "reset-pod"
	RestoreResetAll CapacityRestore = "reset-all"
	RestoreRelease  CapacityRestore = "release"
)

type Phase string

const (
	Starting   Phase = "starting"
	Serving    Phase = "serving"
	Recovering Phase = "recovering"
)

type MemberState string

const (
	Candidate MemberState = "candidate"
	Admitted  MemberState = "admitted"
	Excluded  MemberState = "excluded"
	Rejected  MemberState = "rejected"
)

// CallRecord is the last call the controller made for this replica, and how many times it has tried.
type CallRecord struct {
	Kind     string    `json:"kind"`
	Started  time.Time `json:"started,omitzero"`
	Attempts int32     `json:"attempts,omitempty"`
	Result   string    `json:"result,omitempty"`
	Message  string    `json:"message,omitempty"`
}

// ActionKind and ActionResult are the values a CallRecord carries.
const (
	CallApply  = "Apply"
	CallRetry  = "Retrying"
	CallActive = "InProgress"
	CallDone   = "Succeeded"
	CallFailed = "Failed"
)

type PodRecord struct {
	Name     string `json:"name"`
	Identity string `json:"identity"`
	Removing bool   `json:"removing,omitempty"`
}

// Record is one replica's entry in the EngineGroupSet status.
type Record struct {
	Phase  Phase     `json:"phase"`
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`

	Pods    map[string]PodRecord            `json:"pods"`
	Members map[engine.MemberID]MemberState `json:"members"`

	Plan      *engine.Plan `json:"plan,omitempty"`
	PlanSince time.Time    `json:"plan_since,omitzero"`

	Reconfig      *engine.Reconfig    `json:"reconfig,omitempty"`
	ReconfigSince time.Time           `json:"reconfig_since,omitzero"`
	Acceptances   []engine.Acceptance `json:"acceptances,omitempty"`
	Verifying     []engine.MemberID   `json:"verifying,omitempty"`

	LastNoChangeReconfig time.Time `json:"last_no_change_reconfig,omitzero"`
	VerifyFailedSince    time.Time `json:"verify_failed_since,omitzero"`
	UnseenSince          time.Time `json:"unseen_since,omitzero"`

	LastCall *CallRecord `json:"last_call,omitempty"`
	Incident *Incident   `json:"incident,omitempty"`

	// WouldDo is the action a dry run skipped on the last poll.
	WouldDo string `json:"would_do,omitempty"`
}
