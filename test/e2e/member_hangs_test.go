// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/llm-d/llm-d-resiliency-operator/test/e2e/harness"
)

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
