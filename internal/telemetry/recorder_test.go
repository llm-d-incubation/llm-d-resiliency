// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package telemetry_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/llm-d/llm-d-resiliency-operator/internal/controller/enginefault"
	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/telemetry"
)

func TestPhaseAndMemberGauges(t *testing.T) {
	registry := prometheus.NewRegistry()
	rec := telemetry.New(logr.Discard(), time.Minute)
	if err := rec.Register(registry, "ns/group"); err != nil {
		t.Fatal(err)
	}
	if count, err := testutil.GatherAndCount(registry); err != nil || count != 0 {
		t.Fatalf("a process that never stepped reports %d series, err %v", count, err)
	}

	rec.Stepped(&enginefault.Record{
		Phase: enginefault.Recovering,
		Members: map[engine.MemberID]enginefault.MemberState{
			"m0": enginefault.Admitted, "m1": enginefault.Admitted, "m2": enginefault.Admitted, "m3": enginefault.Candidate,
		},
	}, nil)
	expectGauges(t, registry, `
llm_d_iro_members{group="ns/group",state="admitted"} 3
llm_d_iro_members{group="ns/group",state="candidate"} 1
llm_d_iro_members{group="ns/group",state="excluded"} 0
llm_d_iro_members{group="ns/group",state="rejected"} 0
`, `
llm_d_iro_phase{group="ns/group",phase="recovering"} 1
llm_d_iro_phase{group="ns/group",phase="serving"} 0
llm_d_iro_phase{group="ns/group",phase="starting"} 0
`)

	rec.Stepped(&enginefault.Record{
		Phase: enginefault.Serving,
		Members: map[engine.MemberID]enginefault.MemberState{
			"m0": enginefault.Admitted, "m1": enginefault.Admitted, "m2": enginefault.Admitted, "m3": enginefault.Excluded,
		},
	}, errors.New("a failed step still reports the saved record"))
	expectGauges(t, registry, `
llm_d_iro_members{group="ns/group",state="admitted"} 3
llm_d_iro_members{group="ns/group",state="candidate"} 0
llm_d_iro_members{group="ns/group",state="excluded"} 1
llm_d_iro_members{group="ns/group",state="rejected"} 0
`, `
llm_d_iro_phase{group="ns/group",phase="recovering"} 0
llm_d_iro_phase{group="ns/group",phase="serving"} 1
llm_d_iro_phase{group="ns/group",phase="starting"} 0
`)
}

func expectGauges(t *testing.T, registry *prometheus.Registry, members, phase string) {
	t.Helper()
	want := `
# HELP llm_d_iro_members Engine group members by state.
# TYPE llm_d_iro_members gauge` + members + `# HELP llm_d_iro_phase 1 for the current phase of the engine group, 0 for the others.
# TYPE llm_d_iro_phase gauge` + phase
	if err := testutil.GatherAndCompare(registry, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
}
