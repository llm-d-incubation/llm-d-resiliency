// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"

	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
)

// ErrConflict reports a record another writer saved first.
var ErrConflict = errors.New("record conflict")

// ErrNoRecord reports that the store holds no record for this replica yet.
var ErrNoRecord = errors.New("no record")

// Store keeps one replica's record. Load reports ErrNoRecord when there is none. Save reports ErrConflict when the
// record moved under the caller.
type Store interface {
	Load(ctx context.Context) (*Record, error)
	Save(ctx context.Context, record *Record) error
}

// Clone copies a record, so a caller can change it without changing the saved one.
func (record *Record) Clone() *Record {
	if record == nil {
		return nil
	}
	out := *record
	out.Pods = maps.Clone(record.Pods)
	out.Members = maps.Clone(record.Members)
	out.Acceptances = slices.Clone(record.Acceptances)
	out.Verifying = slices.Clone(record.Verifying)
	out.Reconfig = cloneReconfig(record.Reconfig)
	out.Plan = clonePlan(record.Plan)
	if record.LastCall != nil {
		call := *record.LastCall
		out.LastCall = &call
	}
	out.Incident = record.Incident.Clone()
	return &out
}

func clonePlan(plan *engine.Plan) *engine.Plan {
	if plan == nil {
		return nil
	}
	out := *plan
	out.Participants = slices.Clone(plan.Participants)
	out.Remove = slices.Clone(plan.Remove)
	out.Add = slices.Clone(plan.Add)
	return &out
}

func cloneReconfig(reconfig *engine.Reconfig) *engine.Reconfig {
	if reconfig == nil {
		return nil
	}
	out := *reconfig
	out.Participants = slices.Clone(reconfig.Participants)
	out.Remove = slices.Clone(reconfig.Remove)
	out.Add = slices.Clone(reconfig.Add)
	return &out
}

// Clone copies an incident, so a caller can append to it without changing the saved one.
func (incident *Incident) Clone() *Incident {
	if incident == nil {
		return nil
	}
	out := *incident
	out.Affected = slices.Clone(incident.Affected)
	out.Pods = slices.Clone(incident.Pods)
	out.Nodes = slices.Clone(incident.Nodes)
	out.Reconfigs = slices.Clone(incident.Reconfigs)
	return &out
}

func sameRecord(left, right *Record) bool {
	return reflect.DeepEqual(left, right)
}
