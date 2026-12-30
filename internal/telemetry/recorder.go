// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

// Package telemetry reports what the controller does. See docs/components/telemetry.md.
package telemetry

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/llm-d/llm-d-resiliency-operator/internal/controller/enginefault"
	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

// Recorder writes one log line per event and reports the phase and the members as gauges.
// The other metrics, Events and incident history come with #25 and #30.
type Recorder struct {
	log     logr.Logger
	stale   time.Duration
	phase   *prometheus.GaugeVec
	members *prometheus.GaugeVec
	mu      sync.Mutex
	last    time.Time
}

var _ enginefault.Recorder = (*Recorder)(nil)

func New(log logr.Logger, stale time.Duration) *Recorder {
	return &Recorder{
		log: log, stale: stale,
		phase: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "llm_d_iro_phase", Help: "1 for the current phase of the engine group, 0 for the others.",
		}, []string{"phase"}),
		members: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "llm_d_iro_members", Help: "Engine group members by state.",
		}, []string{"state"}),
	}
}

// Register exposes the metrics of one engine group, named <namespace>/<workload name>.
func (rec *Recorder) Register(registry prometheus.Registerer, group string) error {
	registry = prometheus.WrapRegistererWith(prometheus.Labels{"group": group}, registry)
	return errors.Join(registry.Register(rec.phase), registry.Register(rec.members))
}

func (rec *Recorder) Stepped(record *enginefault.Record, err error) {
	rec.mu.Lock()
	rec.last = time.Now()
	rec.mu.Unlock()
	rec.setGauges(record)
	if err != nil {
		rec.log.Error(err, "step failed", "phase", record.Phase, "reason", record.Reason)
	}
}

func (rec *Recorder) setGauges(record *enginefault.Record) {
	for _, phase := range []enginefault.Phase{enginefault.Starting, enginefault.Serving, enginefault.Recovering} {
		value := 0.0
		if phase == record.Phase {
			value = 1
		}
		rec.phase.WithLabelValues(string(phase)).Set(value)
	}
	counts := map[enginefault.MemberState]int{
		enginefault.Candidate: 0, enginefault.Admitted: 0, enginefault.Excluded: 0, enginefault.Rejected: 0,
	}
	for _, state := range record.Members {
		counts[state]++
	}
	for state, count := range counts {
		rec.members.WithLabelValues(string(state)).Set(float64(count))
	}
}

func (rec *Recorder) PhaseChanged(from, to enginefault.Phase, reason string) {
	rec.log.Info("phase changed", "from", from, "to", to, "reason", reason)
}

func (rec *Recorder) IncidentOpened(incident *enginefault.Incident) {
	rec.log.Info("incident opened", "incident", incident.ID, "cause", incident.Cause,
		"affected", incident.Affected, "nodes", incident.Nodes)
}

func (rec *Recorder) ReconfigStarted(reconfig *engine.Reconfig, plan *engine.Plan) {
	rec.log.Info("reconfig started", "reconfig", reconfig.ID, "remove", reconfig.Remove, "add", reconfig.Add, "reason", plan.Reason)
}

func (rec *Recorder) ReconfigFinished(reconfig *engine.Reconfig, progress engine.Progress) {
	rec.log.Info("reconfig finished", "reconfig", reconfig.ID, "state", progress.State, "scope", progress.Scope,
		"reason", progress.Reason)
}

func (rec *Recorder) PodResetRequested(pods []workload.PodRef, err error) {
	rec.log.Info("pod reset requested", "pods", pods, "error", err)
}

func (rec *Recorder) ResetAllRequested(reason enginefault.ResetReason, pods []workload.PodRef) {
	rec.log.Info("group reset requested", "reason", reason, "pods", len(pods))
}

func (rec *Recorder) ReleaseRequested(pods []workload.PodRef, err error) {
	rec.log.Info("release requested", "pods", pods, "error", err)
}

func (rec *Recorder) SaveFailed(err error) {
	rec.log.Error(err, "journal save failed")
}

func (rec *Recorder) IncidentClosed(incident *enginefault.Incident) {
	rec.log.Info("incident closed", "incident", incident.ID, "outcome", incident.Outcome,
		"total", incident.Durations.Total)
}

func (rec *Recorder) WouldDo(from, to, reason string) {
	if to == "" {
		rec.log.Info("dry run: nothing to do any more", "was", from, "reason", reason)
		return
	}
	rec.log.Info("dry run: would "+to, "reason", reason)
}

// Ready fails once the loop has stepped and then stopped stepping.
func (rec *Recorder) Ready() error {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if !rec.last.IsZero() && time.Since(rec.last) > rec.stale {
		return fmt.Errorf("no completed step for %s", time.Since(rec.last).Round(time.Second))
	}
	return nil
}
