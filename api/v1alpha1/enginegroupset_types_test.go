// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//nolint:testpackage // The tag pins are read from the types themselves.
package v1alpha1

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// TestJSONNames pins the field names the design documents, so a rename cannot slip through.
func TestJSONNames(t *testing.T) {
	for _, test := range []struct {
		name  string
		value any
		want  map[string]string
	}{
		{
			"spec",
			EngineGroupSetSpec{},
			map[string]string{"Workload": "workload", "Engine": "engine", "Selector": "selector", "Policy": "policy"},
		},
		{
			"status",
			EngineGroupSetStatus{},
			map[string]string{
				"ObservedGeneration": "observedGeneration",
				"Target":             "target",
				"ObservedReplicas":   "observedReplicas",
				"Conditions":         "conditions",
				"Groups":             "groups",
			},
		},
		{
			"target",
			TargetStatus{},
			map[string]string{"Name": "name", "UID": "uid"},
		},
		{
			"group",
			GroupStatus{},
			map[string]string{
				"Index":                "index",
				"Phase":                "phase",
				"Reason":               "reason",
				"Since":                "since",
				"UnseenSince":          "unseenSince",
				"LastNoChangeReconfig": "lastNoChangeReconfig",
				"Pods":                 "pods",
				"Members":              "members",
				"Plan":                 "plan",
				"LastAction":           "lastAction",
				"Incident":             "incident",
			},
		},
		{
			"pod",
			PodStatus{},
			map[string]string{"Name": "name", "UID": "uid", "Identity": "identity", "Removing": "removing"},
		},
		{
			"member",
			MemberStatus{},
			map[string]string{"ID": "id", "State": "state", "Terminal": "terminal", "Detail": "detail"},
		},
		{
			"plan",
			PlanStatus{},
			map[string]string{
				"Kind":              "kind",
				"Reason":            "reason",
				"Participants":      "participants",
				"Remove":            "remove",
				"Add":               "add",
				"FirstSeen":         "firstSeen",
				"Disposition":       "disposition",
				"ReconfigID":        "reconfigID",
				"SentAt":            "sentAt",
				"Acceptances":       "acceptances",
				"Verifying":         "verifying",
				"VerifyFailedSince": "verifyFailedSince",
			},
		},
		{
			"action",
			ActionStatus{},
			map[string]string{
				"Kind":       "kind",
				"StartedAt":  "startedAt",
				"FinishedAt": "finishedAt",
				"Attempts":   "attempts",
				"Result":     "result",
				"Message":    "message",
			},
		},
		{
			"incident",
			IncidentStatus{},
			map[string]string{
				"ID":       "id",
				"Opened":   "opened",
				"Cause":    "cause",
				"Affected": "affected",
				"Pods":     "pods",
				"Nodes":    "nodes",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := jsonNames(test.value)
			for field, name := range test.want {
				if got[field] != name {
					t.Errorf("%s.%s is %q, want %q", test.name, field, got[field], name)
				}
			}
			if len(got) != len(test.want) {
				t.Errorf("%s has %d fields, want %d: %v", test.name, len(got), len(test.want), got)
			}
		})
	}
}

func jsonNames(value any) map[string]string {
	names := map[string]string{}
	kind := reflect.TypeOf(value)
	for index := range kind.NumField() {
		field := kind.Field(index)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		names[field.Name] = name
	}
	return names
}

func TestStatusRoundTripsAndCopies(t *testing.T) {
	since := metav1.NewTime(time.Date(2026, 12, 14, 10, 0, 4, 0, time.UTC))
	opened := metav1.NewTime(time.Date(2026, 12, 14, 10, 0, 1, 0, time.UTC))
	group := EngineGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "dsv4-decode", Namespace: "llm-d"},
		Spec: EngineGroupSetSpec{
			Workload: "lws",
			Engine:   "vllm",
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{
				"llm-d.ai/deployment": "deepseek_v4_serving",
				"llm-d.ai/role":       "decode",
			}},
			Policy: "dsv4-decode",
		},
		Status: EngineGroupSetStatus{
			ObservedGeneration: 1,
			Target:             &TargetStatus{Name: "dsv4-decode", UID: "l1"},
			ObservedReplicas:   2,
			Groups: []GroupStatus{
				{
					Index:   0,
					Phase:   PhaseRecovering,
					Reason:  "remove dead dp3@identity-d1 (dead)",
					Since:   &since,
					Pods:    []PodStatus{{Name: "pod-3", UID: "d1", Identity: "identity-d1"}},
					Members: []MemberStatus{{ID: "dp3@identity-d1", State: MemberAdmitted, Terminal: true, Detail: "dead"}},
					Plan: &PlanStatus{
						Kind:         "Change",
						Participants: []string{"dp0@identity-a1"},
						Remove:       []string{"dp3@identity-d1"},
						FirstSeen:    &since,
						Disposition:  DispositionSent,
						ReconfigID:   "iro-ft-7c1e",
						Acceptances:  []AcceptanceStatus{{Member: "dp0@identity-a1", Accepted: true}},
					},
					LastAction: &ActionStatus{Kind: ActionApply, Attempts: 1, Result: ResultInProgress},
					Incident:   &IncidentStatus{ID: "inc-7c1e", Opened: &opened, Cause: "dp3 is dead", Affected: []string{"dp3@identity-d1"}},
				},
			},
		},
	}

	encoded, err := json.Marshal(&group)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded EngineGroupSet
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	again, err := json.Marshal(&decoded)
	if err != nil {
		t.Fatalf("marshal again: %v", err)
	}
	if !bytes.Equal(again, encoded) {
		t.Fatalf("round trip changed the object:\n%s\n%s", encoded, again)
	}

	var object runtime.Object = &group
	copied, ok := object.DeepCopyObject().(*EngineGroupSet)
	if !ok {
		t.Fatalf("DeepCopyObject returned %T", object.DeepCopyObject())
	}
	decoded.Status.Groups[0].Members[0].State = MemberExcluded
	decoded.Status.Groups[0].Plan.Remove[0] = "dp9@identity-z9"
	if copied.Status.Groups[0].Members[0].State != MemberAdmitted {
		t.Error("the copy shares the member slice with the original")
	}
	if copied.Status.Groups[0].Plan.Remove[0] != "dp3@identity-d1" {
		t.Error("the copy shares the plan's remove slice with the original")
	}
	if got := copied.Status.Groups[0].Since; got == nil || !got.Time.Equal(since.Time) {
		t.Error("the copy lost the since time")
	}
}
