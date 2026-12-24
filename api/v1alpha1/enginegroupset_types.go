// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition types of the set as a whole.
const (
	ConditionAccepted    = "Accepted"
	ConditionReady       = "Ready"
	ConditionProgressing = "Progressing"
	ConditionDegraded    = "Degraded"
)

// Phase is the state of one replica's recovery.
type Phase string

const (
	PhaseStarting   Phase = "starting"
	PhaseServing    Phase = "serving"
	PhaseRecovering Phase = "recovering"
)

// MemberState is the controller's standing with one engine member.
type MemberState string

const (
	MemberCandidate MemberState = "candidate"
	MemberAdmitted  MemberState = "admitted"
	MemberExcluded  MemberState = "excluded"
	MemberRejected  MemberState = "rejected"
)

// Disposition says what the controller did with the plan.
type Disposition string

const (
	DispositionProposed  Disposition = "proposed"
	DispositionWaiting   Disposition = "waiting"
	DispositionSent      Disposition = "sent"
	DispositionSucceeded Disposition = "succeeded"
	DispositionFailed    Disposition = "failed"
	DispositionDropped   Disposition = "dropped"
	DispositionNone      Disposition = "none"
)

// ActionKind is one engine or workload call the controller makes.
type ActionKind string

const (
	ActionProbe          ActionKind = "Probe"
	ActionApply          ActionKind = "Apply"
	ActionVerify         ActionKind = "Verify"
	ActionSetActivePorts ActionKind = "SetActivePorts"
	ActionReset          ActionKind = "Reset"
	ActionResetAll       ActionKind = "ResetAll"
	ActionRelease        ActionKind = "Release"
)

// ActionResult is how an action ended.
type ActionResult string

const (
	ResultInProgress  ActionResult = "InProgress"
	ResultRetrying    ActionResult = "Retrying"
	ResultSucceeded   ActionResult = "Succeeded"
	ResultFailed      ActionResult = "Failed"
	ResultUnsupported ActionResult = "Unsupported"
	ResultUnknown     ActionResult = "Unknown"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=egs,categories=llm-d
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EngineGroupSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EngineGroupSetSpec   `json:"spec"`
	Status EngineGroupSetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type EngineGroupSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []EngineGroupSet `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="self.workload == oldSelf.workload",message="workload plugin is immutable"
// +kubebuilder:validation:XValidation:rule="self.engine == oldSelf.engine",message="engine plugin is immutable"
// +kubebuilder:validation:XValidation:rule="self.selector == oldSelf.selector",message="selector is immutable"
type EngineGroupSetSpec struct {
	// Workload is the registered workload plugin.
	Workload string `json:"workload"`
	// Engine is the registered engine plugin.
	Engine string `json:"engine"`
	// Selector finds the one workload object this set enrols, and its Pods by the same labels.
	Selector metav1.LabelSelector `json:"selector"`
	// Policy is the key of this deployment's policy in the policies ConfigMap. Empty means default.
	Policy string `json:"policy,omitempty"`
}

// EngineGroupSetStatus is the controller's record, and what people read.
type EngineGroupSetStatus struct {
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Target             *TargetStatus      `json:"target,omitempty"`
	ObservedReplicas   int32              `json:"observedReplicas"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
	Groups             []GroupStatus      `json:"groups,omitempty"`
}

// TargetStatus is the workload object the selector matched.
type TargetStatus struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// GroupStatus is the record of one replica, keyed by the index the target gives it.
type GroupStatus struct {
	Index                int32           `json:"index"`
	Phase                Phase           `json:"phase"`
	Reason               string          `json:"reason,omitempty"`
	Since                *metav1.Time    `json:"since,omitempty"`
	UnseenSince          *metav1.Time    `json:"unseenSince,omitempty"`
	LastNoChangeReconfig *metav1.Time    `json:"lastNoChangeReconfig,omitempty"`
	Pods                 []PodStatus     `json:"pods,omitempty"`
	Members              []MemberStatus  `json:"members,omitempty"`
	Plan                 *PlanStatus     `json:"plan,omitempty"`
	LastAction           *ActionStatus   `json:"lastAction,omitempty"`
	Incident             *IncidentStatus `json:"incident,omitempty"`
}

// PodStatus is one Pod the workload reports for the replica, with the one fact the record needs of it.
type PodStatus struct {
	Name     string `json:"name"`
	UID      string `json:"uid"`
	Identity string `json:"identity"`
	Removing bool   `json:"removing,omitempty"`
}

// MemberStatus is the controller's standing with one member. An admitted member with no detail is serving.
type MemberStatus struct {
	ID       string      `json:"id"`
	State    MemberState `json:"state"`
	Terminal bool        `json:"terminal,omitempty"`
	Detail   string      `json:"detail,omitempty"`
}

// PlanStatus is the policy's plan, the request it became, and how far that got.
type PlanStatus struct {
	Kind         string       `json:"kind"`
	Reason       string       `json:"reason,omitempty"`
	Participants []string     `json:"participants,omitempty"`
	Remove       []string     `json:"remove,omitempty"`
	Add          []string     `json:"add,omitempty"`
	FirstSeen    *metav1.Time `json:"firstSeen,omitempty"`
	Disposition  Disposition  `json:"disposition,omitempty"`

	ReconfigID        string             `json:"reconfigID,omitempty"`
	SentAt            *metav1.Time       `json:"sentAt,omitempty"`
	Acceptances       []AcceptanceStatus `json:"acceptances,omitempty"`
	Verifying         []string           `json:"verifying,omitempty"`
	VerifyFailedSince *metav1.Time       `json:"verifyFailedSince,omitempty"`
}

// AcceptanceStatus is what one participant answered to Apply.
type AcceptanceStatus struct {
	Member   string `json:"member"`
	Accepted bool   `json:"accepted"`
	Error    string `json:"error,omitempty"`
}

// ActionStatus is the last engine or workload call, its attempts and its result.
type ActionStatus struct {
	Kind       ActionKind   `json:"kind"`
	StartedAt  *metav1.Time `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	Attempts   int32        `json:"attempts,omitempty"`
	Result     ActionResult `json:"result,omitempty"`
	Message    string       `json:"message,omitempty"`
}

// IncidentStatus is the open incident, when there is one.
type IncidentStatus struct {
	ID       string       `json:"id"`
	Opened   *metav1.Time `json:"opened,omitempty"`
	Cause    string       `json:"cause,omitempty"`
	Affected []string     `json:"affected,omitempty"`
	Pods     []string     `json:"pods,omitempty"`
	Nodes    []string     `json:"nodes,omitempty"`
}
