// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault

import (
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	irov1alpha1 "github.com/llm-d/llm-d-resiliency-operator/api/v1alpha1"
	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

// groupStatus is one replica's record in the shape the API carries. The fields the API does not carry are
// listed in docs/design/namespaced-controller.md, under "What the entry leaves out".
func groupStatus(index int32, record *Record) irov1alpha1.GroupStatus {
	return irov1alpha1.GroupStatus{
		Index:                index,
		Phase:                irov1alpha1.Phase(record.Phase),
		Reason:               record.Reason,
		Since:                timeStatus(record.Since),
		UnseenSince:          timeStatus(record.UnseenSince),
		LastNoChangeReconfig: timeStatus(record.LastNoChangeReconfig),
		Pods:                 podStatuses(record.Pods),
		Members:              memberStatuses(record.Members),
		Plan:                 planStatus(record),
		LastAction:           callStatus(record.LastCall),
		Incident:             incidentStatus(record.Incident),
	}
}

// groupRecord reads one replica's record back from its status entry.
func groupRecord(status *irov1alpha1.GroupStatus) *Record {
	record := &Record{
		Phase:                Phase(status.Phase),
		Reason:               status.Reason,
		Since:                timeRecord(status.Since),
		UnseenSince:          timeRecord(status.UnseenSince),
		LastNoChangeReconfig: timeRecord(status.LastNoChangeReconfig),
		Pods:                 podsRecord(status.Pods),
		Members:              membersRecord(status.Members),
		LastCall:             callRecord(status.LastAction),
		Incident:             incidentRecord(status.Incident),
	}
	if plan := status.Plan; plan != nil && plan.ReconfigID == "" && plan.Kind != "" {
		record.Plan = &engine.Plan{
			Kind:         engine.PlanKind(plan.Kind),
			Reason:       plan.Reason,
			Participants: memberIDs(plan.Participants),
			Remove:       memberIDs(plan.Remove),
			Add:          memberIDs(plan.Add),
		}
		record.PlanSince = timeRecord(plan.FirstSeen)
	}
	if plan := status.Plan; plan != nil && plan.ReconfigID != "" {
		record.Reconfig = &engine.Reconfig{
			ID:           plan.ReconfigID,
			Participants: memberIDs(plan.Participants),
			Remove:       memberIDs(plan.Remove),
			Add:          memberIDs(plan.Add),
		}
		record.ReconfigSince = timeRecord(plan.SentAt)
		record.VerifyFailedSince = timeRecord(plan.VerifyFailedSince)
		record.Verifying = memberIDs(plan.Verifying)
		for _, acceptance := range plan.Acceptances {
			record.Acceptances = append(record.Acceptances, engine.Acceptance{
				Member:   engine.MemberID(acceptance.Member),
				Accepted: acceptance.Accepted,
				Error:    acceptance.Error,
			})
		}
	}
	return record
}

func podStatuses(pods map[string]PodRecord) []irov1alpha1.PodStatus {
	if len(pods) == 0 {
		return nil
	}
	statuses := make([]irov1alpha1.PodStatus, 0, len(pods))
	for uid, pod := range pods {
		statuses = append(statuses, irov1alpha1.PodStatus{
			Name:     pod.Name,
			UID:      uid,
			Identity: pod.Identity,
			Removing: pod.Removing,
		})
	}
	slices.SortFunc(statuses, func(left, right irov1alpha1.PodStatus) int {
		return compareUID(left.UID, right.UID)
	})
	return statuses
}

func podsRecord(statuses []irov1alpha1.PodStatus) map[string]PodRecord {
	pods := make(map[string]PodRecord, len(statuses))
	for _, status := range statuses {
		pods[status.UID] = PodRecord{Name: status.Name, Identity: status.Identity, Removing: status.Removing}
	}
	return pods
}

func memberStatuses(members map[engine.MemberID]MemberState) []irov1alpha1.MemberStatus {
	if len(members) == 0 {
		return nil
	}
	statuses := make([]irov1alpha1.MemberStatus, 0, len(members))
	for id, state := range members {
		statuses = append(statuses, irov1alpha1.MemberStatus{
			ID:    string(id),
			State: irov1alpha1.MemberState(state),
		})
	}
	slices.SortFunc(statuses, func(left, right irov1alpha1.MemberStatus) int {
		return compareUID(left.ID, right.ID)
	})
	return statuses
}

func membersRecord(statuses []irov1alpha1.MemberStatus) map[engine.MemberID]MemberState {
	members := make(map[engine.MemberID]MemberState, len(statuses))
	for _, status := range statuses {
		members[engine.MemberID(status.ID)] = MemberState(status.State)
	}
	return members
}

func planStatus(record *Record) *irov1alpha1.PlanStatus {
	if record.Reconfig != nil {
		return reconfigStatus(record)
	}
	if record.Plan == nil {
		return nil
	}
	status := &irov1alpha1.PlanStatus{
		Kind:         string(record.Plan.Kind),
		Reason:       record.Plan.Reason,
		Participants: names(record.Plan.Participants),
		Remove:       names(record.Plan.Remove),
		Add:          names(record.Plan.Add),
		FirstSeen:    timeStatus(record.PlanSince),
		Disposition:  irov1alpha1.DispositionProposed,
	}
	switch record.Plan.Kind {
	case engine.Healthy:
		status.Disposition = irov1alpha1.DispositionNone
	case engine.Wait:
		status.Disposition = irov1alpha1.DispositionWaiting
	}
	return status
}

func reconfigStatus(record *Record) *irov1alpha1.PlanStatus {
	return &irov1alpha1.PlanStatus{
		Kind:              string(engine.Change),
		Participants:      names(record.Reconfig.Participants),
		Remove:            names(record.Reconfig.Remove),
		Add:               names(record.Reconfig.Add),
		Disposition:       irov1alpha1.DispositionSent,
		ReconfigID:        record.Reconfig.ID,
		SentAt:            timeStatus(record.ReconfigSince),
		Acceptances:       acceptancesStatus(record.Acceptances),
		Verifying:         names(record.Verifying),
		VerifyFailedSince: timeStatus(record.VerifyFailedSince),
	}
}

func acceptancesStatus(acceptances []engine.Acceptance) []irov1alpha1.AcceptanceStatus {
	if len(acceptances) == 0 {
		return nil
	}
	statuses := make([]irov1alpha1.AcceptanceStatus, 0, len(acceptances))
	for _, acceptance := range acceptances {
		statuses = append(statuses, irov1alpha1.AcceptanceStatus{
			Member:   string(acceptance.Member),
			Accepted: acceptance.Accepted,
			Error:    acceptance.Error,
		})
	}
	return statuses
}

func callStatus(call *CallRecord) *irov1alpha1.ActionStatus {
	if call == nil {
		return nil
	}
	return &irov1alpha1.ActionStatus{
		Kind:      irov1alpha1.ActionKind(call.Kind),
		StartedAt: timeStatus(call.Started),
		Attempts:  call.Attempts,
		Result:    irov1alpha1.ActionResult(call.Result),
		Message:   call.Message,
	}
}

func callRecord(status *irov1alpha1.ActionStatus) *CallRecord {
	if status == nil {
		return nil
	}
	return &CallRecord{
		Kind:     string(status.Kind),
		Started:  timeRecord(status.StartedAt),
		Attempts: status.Attempts,
		Result:   string(status.Result),
		Message:  status.Message,
	}
}

func incidentStatus(incident *Incident) *irov1alpha1.IncidentStatus {
	if incident == nil {
		return nil
	}
	status := &irov1alpha1.IncidentStatus{
		ID:       incident.ID,
		Opened:   timeStatus(incident.Opened),
		Cause:    incident.Cause,
		Affected: names(incident.Affected),
		Nodes:    slices.Clone(incident.Nodes),
	}
	for _, pod := range incident.Pods {
		status.Pods = append(status.Pods, pod.Name)
	}
	return status
}

func incidentRecord(status *irov1alpha1.IncidentStatus) *Incident {
	if status == nil {
		return nil
	}
	incident := &Incident{
		ID:       status.ID,
		Opened:   timeRecord(status.Opened),
		Cause:    status.Cause,
		Affected: memberIDs(status.Affected),
		Nodes:    slices.Clone(status.Nodes),
	}
	for _, name := range status.Pods {
		incident.Pods = append(incident.Pods, workload.PodRef{Name: name})
	}
	return incident
}

func names(ids []engine.MemberID) []string {
	if len(ids) == 0 {
		return nil
	}
	values := make([]string, 0, len(ids))
	for _, id := range ids {
		values = append(values, string(id))
	}
	return values
}

func memberIDs(values []string) []engine.MemberID {
	if len(values) == 0 {
		return nil
	}
	ids := make([]engine.MemberID, 0, len(values))
	for _, value := range values {
		ids = append(ids, engine.MemberID(value))
	}
	return ids
}

func timeStatus(value time.Time) *metav1.Time {
	if value.IsZero() {
		return nil
	}
	status := metav1.NewTime(value)
	return &status
}

func timeRecord(value *metav1.Time) time.Time {
	if value == nil {
		return time.Time{}
	}
	return value.Time
}

func compareUID(left, right string) int {
	switch {
	case left < right:
		return -1
	case left > right:
		return 1
	}
	return 0
}
