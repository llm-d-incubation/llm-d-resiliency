// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/llm-d/llm-d-resiliency-operator/test/e2e/harness"
)

// runMemberHangRetry stalls rank 3's engine while every rank generates. After
// its peers report the collective fault, rank 3 resumes and reports unhealthy;
// IRO retries the same members without excluding anyone or resetting the group.
func runMemberHangRetry(tb harness.TB, env *harness.Env, config *harness.Config) {
	tb.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	before := env.WaitServing(tb, config.Ranks)
	podBefore := env.PodState(tb)
	if err := env.Kube.AllCompletions(ctx, config, 6); err != nil {
		tb.Fatalf("baseline completions: %v", err)
	}
	logsBefore := env.IROLogs(tb)

	loadDone := startLoad(ctx, env, config)
	time.Sleep(config.KillDelay)
	requireLoadRunning(tb, loadDone, config)
	if output, err := env.Kube.StallRank(ctx, config, 3); err != nil {
		tb.Fatalf("stall rank 3: %v: %s", err, output)
	}

	// Resume as soon as a peer reports the fault, before the per-request pause
	// timeout can expire against the stopped engine.
	err := harness.Eventually(ctx, config.Pause, 500*time.Millisecond, func(ctx context.Context) error {
		status, err := env.Kube.RankStatus(ctx, config, 0)
		if err != nil {
			return err
		}
		if status != "unhealthy" {
			return fmt.Errorf("rank 0 status %s, want unhealthy", status)
		}
		return nil
	})
	if err != nil {
		tb.Fatalf("wait for peers to report the stalled rank: %v", err)
	}
	if output, err := env.Kube.ResumeRank(ctx, config, 3); err != nil {
		tb.Fatalf("resume rank 3: %v: %s", err, output)
	}

	after := env.WaitJournal(tb, config.Recovery, func(journal harness.Journal) bool {
		return journal.Phase == "serving" && journal.Reason == "verified" &&
			len(journal.Admitted()) == config.Ranks
	})
	env.WaitActivePorts(ctx, tb, after)
	if len(after.Excluded()) != 0 {
		tb.Fatalf("retry excluded a member: %v", after.Members)
	}
	if !slices.Equal(before.Admitted(), after.Admitted()) {
		tb.Fatalf("members changed: %v -> %v", before.Admitted(), after.Admitted())
	}

	logs := env.IROLogs(tb)
	if count := harness.CountMarker(logs, `"reconfig started"`) - harness.CountMarker(logsBefore, `"reconfig started"`); count != 1 {
		tb.Fatalf("reconfig started %d times, want 1", count)
	}
	line := harness.LastLineContaining(logs, `"reconfig started"`)
	if !strings.Contains(line, `reason="retry`) {
		tb.Fatalf("reconfig is not a retry: %s", line)
	}
	if !emptyField(line, "remove") {
		tb.Fatalf("retry removes a member: %s", line)
	}
	if !emptyField(line, "add") {
		tb.Fatalf("retry adds a member: %s", line)
	}
	resets := harness.CountMarker(logs, `"group reset requested"`) - harness.CountMarker(logsBefore, `"group reset requested"`)
	if resets != 0 {
		tb.Fatalf("group reset requested %d times, want 0", resets)
	}

	podAfter := env.PodState(tb)
	if podBefore.UID != podAfter.UID || podBefore.Restarts != podAfter.Restarts {
		tb.Fatalf("Pod changed: uid %s -> %s, restarts %d -> %d",
			podBefore.UID, podAfter.UID, podBefore.Restarts, podAfter.Restarts)
	}
	if err := env.Kube.AllCompletions(ctx, config, 6); err != nil {
		tb.Fatalf("completions after retry: %v", err)
	}
}

// runMemberHangReset stalls rank 3's engine and leaves it stopped. Its peers
// report the collective fault, rank 3 never reports unhealthy, and IRO resets
// the group with reconfig_failed instead of excluding any member.
func runMemberHangReset(tb harness.TB, env *harness.Env, config *harness.Config) {
	tb.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env.WaitServing(tb, config.Ranks)
	podBefore := env.PodState(tb)
	if err := env.Kube.AllCompletions(ctx, config, 6); err != nil {
		tb.Fatalf("baseline completions: %v", err)
	}
	logsBefore := env.IROLogs(tb)

	loadDone := startLoad(ctx, env, config)
	time.Sleep(config.KillDelay)
	requireLoadRunning(tb, loadDone, config)
	if output, err := env.Kube.StallRank(ctx, config, 3); err != nil {
		tb.Fatalf("stall rank 3: %v: %s", err, output)
	}

	recovering := env.WaitJournal(tb, config.Pause, func(journal harness.Journal) bool {
		return journal.Phase == "recovering" && strings.Contains(journal.Reason, "unhealthy")
	})
	if len(recovering.Excluded()) != 0 {
		tb.Fatalf("journal excludes a member while stalled: %v", recovering.Members)
	}
	if len(recovering.Members) != config.Ranks {
		tb.Fatalf("members while stalled = %d, want %d", len(recovering.Members), config.Ranks)
	}

	env.WaitJournal(tb, config.Recovery, func(journal harness.Journal) bool {
		return journal.Phase == "starting" && strings.Contains(journal.Reason, "reconfig_failed")
	})
	var logs string
	err := harness.Eventually(ctx, 30*time.Second, 500*time.Millisecond, func(ctx context.Context) error {
		current, err := env.Kube.Logs(ctx, config.IRONamespace, config.IRODeployment)
		if err != nil {
			return err
		}
		if strings.TrimSpace(current) == "" {
			return fmt.Errorf("IRO log is empty")
		}
		logs = current
		if harness.CountMarker(current, `"group reset requested"`) ==
			harness.CountMarker(logsBefore, `"group reset requested"`) {
			return fmt.Errorf("group reset not logged yet")
		}
		return nil
	})
	if err != nil {
		tb.Fatalf("wait for group reset log: %v", err)
	}
	if count := harness.CountMarker(logs, `"reconfig started"`) - harness.CountMarker(logsBefore, `"reconfig started"`); count != 1 {
		tb.Fatalf("reconfig started %d times, want 1", count)
	}
	resets := harness.CountMarker(logs, `"group reset requested"`) - harness.CountMarker(logsBefore, `"group reset requested"`)
	if resets != 1 {
		tb.Fatalf("group reset requested %d times, want 1", resets)
	}
	line := harness.LastLineContaining(logs, `"group reset requested"`)
	if !strings.Contains(line, "reconfig_failed") || strings.Contains(line, "diagnosis_deadline") {
		tb.Fatalf("reset reason is not reconfig_failed: %s", line)
	}

	after := env.WaitServing(tb, config.Ranks)
	if len(after.Excluded()) != 0 {
		tb.Fatalf("reset left excluded members: %v", after.Members)
	}
	podAfter := env.PodState(tb)
	if podAfter.UID == podBefore.UID {
		tb.Fatalf("Pod UID did not change after reset: %s", podAfter.UID)
	}
	if !after.PodListed(podAfter.UID) {
		tb.Fatalf("journal does not list new Pod UID %s", podAfter.UID)
	}
	if !after.MembersMatchPods() {
		tb.Fatalf("admitted members do not match the journal's Pods: %v", after.Members)
	}
	if err := env.Kube.AllCompletions(ctx, config, 6); err != nil {
		tb.Fatalf("completions after reset: %v", err)
	}
}
