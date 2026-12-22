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

// TestMemberDies kills one rank's engine while every rank generates. IRO must
// remove that rank in one reconfig, keep the surviving members serving, and
// leave the Pod and the group identity untouched.
func TestMemberDies(t *testing.T) {
	config := harness.FromEnv()
	config.Skip(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	env := harness.Setup(ctx, t, config)
	before := env.WaitServing(t, config.Ranks)
	deadKey := before.KeyForRank(2)
	if deadKey == "" {
		t.Fatalf("journal has no dp2 member: %v", before.MemberIDs())
	}
	podBefore := env.PodState(t)
	if err := env.Kube.AllCompletions(ctx, config, 6); err != nil {
		t.Fatalf("baseline completions: %v", err)
	}
	logsBefore := env.IROLogs(t)

	go func() {
		_ = env.Kube.Load(ctx, config, harness.AllRanks(config.Ranks), config.LoadTokens)
	}()
	time.Sleep(config.KillDelay)
	if output, err := env.Kube.KillRank(ctx, config, 2); err != nil {
		t.Fatalf("kill rank 2: %v: %s", err, output)
	}

	after := env.WaitJournal(t, config.Recovery, func(journal harness.Journal) bool {
		return journal.Phase == "serving" && len(journal.Admitted()) == config.Ranks-1
	})
	if state := after.Members[deadKey]; state != "excluded" {
		t.Fatalf("dead member %s state = %q, want excluded; journal %v", deadKey, state, after.Tally())
	}
	expected := make([]string, 0, config.Ranks-1)
	for _, id := range before.MemberIDs() {
		if id != deadKey {
			expected = append(expected, id)
		}
	}
	if !slices.Equal(after.Admitted(), expected) {
		t.Fatalf("admitted members = %v, want %v", after.Admitted(), expected)
	}

	logs := env.IROLogs(t)
	if count := harness.CountMarker(logs, `"reconfig started"`) - harness.CountMarker(logsBefore, `"reconfig started"`); count != 1 {
		t.Fatalf("reconfig started %d times, want 1", count)
	}
	line := harness.LastLineContaining(logs, `"reconfig started"`)
	if !strings.Contains(line, deadKey) {
		t.Fatalf("reconfig does not remove %s: %s", deadKey, line)
	}
	if !strings.Contains(line, "remove dead") {
		t.Fatalf("reconfig is not a remove: %s", line)
	}
	if !emptyField(line, "add") {
		t.Fatalf("reconfig adds a member: %s", line)
	}
	if count := harness.CountMarker(logs, `"group reset requested"`) - harness.CountMarker(logsBefore, `"group reset requested"`); count != 0 {
		t.Fatalf("group reset requested %d times, want 0", count)
	}

	podAfter := env.PodState(t)
	if podBefore.UID != podAfter.UID || podBefore.Restarts != podAfter.Restarts {
		t.Fatalf("Pod changed: uid %s -> %s, restarts %d -> %d",
			podBefore.UID, podAfter.UID, podBefore.Restarts, podAfter.Restarts)
	}

	for _, rank := range []int{0, 1, 3} {
		code, err := env.Kube.Completion(ctx, config, rank, 6)
		if err != nil {
			t.Fatalf("survivor rank %d completion: %v", rank, err)
		}
		if code != 200 {
			t.Fatalf("survivor rank %d completion returned HTTP %d", rank, code)
		}
	}
}
