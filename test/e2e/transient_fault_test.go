// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llm-d/llm-d-resiliency-operator/test/e2e/harness"
)

// TestTransientFault stalls one rank's engine past the collective timeout, so
// its peers report a fault and the group pauses with no member terminal. After
// the rank resumes, IRO retries with no membership change and the same members
// serve again.
func TestTransientFault(t *testing.T) {
	config := harness.FromEnv()
	config.Skip(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	env := harness.Setup(ctx, t, config)
	before := env.WaitServing(t, config.Ranks)
	podBefore := env.PodState(t)
	if err := env.Kube.AllCompletions(ctx, config, 6); err != nil {
		t.Fatalf("baseline completions: %v", err)
	}
	logsBefore := env.IROLogs(t)

	go func() {
		_ = env.Kube.Load(ctx, config, harness.AllRanks(config.Ranks), config.LoadTokens)
	}()
	time.Sleep(config.KillDelay)
	if output, err := env.Kube.StallRank(ctx, config, 3); err != nil {
		t.Fatalf("stall rank 3: %v: %s", err, output)
	}

	recovering := env.WaitJournal(t, config.Pause, func(journal harness.Journal) bool {
		return journal.Phase == "recovering" && strings.Contains(journal.Reason, "unhealthy")
	})
	if len(recovering.Excluded()) != 0 {
		t.Fatalf("journal excludes a member while stalled: %v", recovering.Members)
	}
	if len(recovering.Members) != config.Ranks {
		t.Fatalf("members while stalled = %d, want %d", len(recovering.Members), config.Ranks)
	}
	if output, err := env.Kube.ResumeRank(ctx, config, 3); err != nil {
		t.Fatalf("resume rank 3: %v: %s", err, output)
	}

	after := env.WaitJournal(t, config.Recovery, func(journal harness.Journal) bool {
		return journal.Phase == "serving" && len(journal.Admitted()) == config.Ranks
	})
	if len(after.Excluded()) != 0 {
		t.Fatalf("retry excluded a member: %v", after.Members)
	}
	if !slices.Equal(before.Admitted(), after.Admitted()) {
		t.Fatalf("members changed: %v -> %v", before.Admitted(), after.Admitted())
	}

	logs := env.IROLogs(t)
	if count := harness.CountMarker(logs, `"reconfig started"`) - harness.CountMarker(logsBefore, `"reconfig started"`); count != 1 {
		t.Fatalf("reconfig started %d times, want 1", count)
	}
	line := harness.LastLineContaining(logs, `"reconfig started"`)
	if !strings.Contains(line, `reason="retry`) {
		t.Fatalf("reconfig is not a retry: %s", line)
	}
	if !emptyField(line, "remove") {
		t.Fatalf("retry removes a member: %s", line)
	}
	if !emptyField(line, "add") {
		t.Fatalf("retry adds a member: %s", line)
	}
	if count := harness.CountMarker(logs, `"group reset requested"`) - harness.CountMarker(logsBefore, `"group reset requested"`); count != 0 {
		t.Fatalf("group reset requested %d times, want 0", count)
	}

	podAfter := env.PodState(t)
	if podBefore.UID != podAfter.UID || podBefore.Restarts != podAfter.Restarts {
		t.Fatalf("Pod changed: uid %s -> %s, restarts %d -> %d",
			podBefore.UID, podAfter.UID, podBefore.Restarts, podAfter.Restarts)
	}
	if err := env.Kube.AllCompletions(ctx, config, 6); err != nil {
		t.Fatalf("completions after retry: %v", err)
	}
}
