// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//nolint:testpackage // The store is unexported.
package enginefault

import (
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	irov1alpha1 "github.com/llm-d/llm-d-resiliency-operator/api/v1alpha1"
	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
)

func storeScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := irov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func storeSet() *irov1alpha1.EngineGroupSet {
	return &irov1alpha1.EngineGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "dsv4-decode", Namespace: "llm-d"},
		Spec:       irov1alpha1.EngineGroupSetSpec{Workload: "lws", Engine: "vllm"},
		Status: irov1alpha1.EngineGroupSetStatus{
			ObservedGeneration: 1,
			Target:             &irov1alpha1.TargetStatus{Name: "dsv4-decode", UID: "l1"},
			ObservedReplicas:   2,
			Groups: []irov1alpha1.GroupStatus{
				{Index: 0, Phase: irov1alpha1.PhaseServing, Reason: "4 ranks healthy"},
			},
		},
	}
}

// newStore builds one store over two fake clients that share the same objects, because the manager reads through
// the API reader and writes through the client.
func newStore(t *testing.T, index int32) *statusStore {
	t.Helper()
	writer := fake.NewClientBuilder().WithScheme(storeScheme(t)).
		WithStatusSubresource(&irov1alpha1.EngineGroupSet{}).WithObjects(storeSet()).Build()
	key := types.NamespacedName{Namespace: "llm-d", Name: "dsv4-decode"}
	return newStatusStore(writer, writer, key, index)
}

func TestStatusStoreLoadsTheReplicaRecord(t *testing.T) {
	store := newStore(t, 0)
	record, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if record == nil || record.Phase != Serving || record.Reason != "4 ranks healthy" {
		t.Fatalf("record = %+v, want replica 0's phase and reason", record)
	}
}

func TestStatusStoreLoadsNothingForAReplicaWithoutAnEntry(t *testing.T) {
	store := newStore(t, 3)
	record, err := store.Load(t.Context())
	if !errors.Is(err, ErrNoRecord) {
		t.Fatalf("load = %v, want ErrNoRecord", err)
	}
	if record != nil {
		t.Fatalf("record = %+v, want none", record)
	}
}

func TestStatusStoreSavesAndKeepsTheRestOfTheObject(t *testing.T) {
	store := newStore(t, 1)
	if _, err := store.Load(t.Context()); !errors.Is(err, ErrNoRecord) {
		t.Fatalf("load = %v, want ErrNoRecord for a replica with no entry", err)
	}
	record := &Record{
		Phase:   Recovering,
		Since:   time.Date(2026, 12, 14, 10, 0, 1, 0, time.UTC),
		Reason:  "remove dead dp3@identity-d1 (dead)",
		Pods:    map[string]PodRecord{"d1": {Name: "pod-3", Identity: "identity-d1"}},
		Members: map[engine.MemberID]MemberState{"dp3@identity-d1": Excluded},
		Reconfig: &engine.Reconfig{
			ID:     "iro-ft-7c1e",
			Remove: []engine.MemberID{"dp3@identity-d1"},
		},
	}
	if err := store.Save(t.Context(), record); err != nil {
		t.Fatal(err)
	}

	back, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if back.Phase != Recovering || back.Reconfig == nil || back.Reconfig.ID != "iro-ft-7c1e" {
		t.Fatalf("record = %+v, want what was saved", back)
	}

	set := storeSet()
	if err := store.reader.Get(t.Context(), store.key, set); err != nil {
		t.Fatal(err)
	}
	if len(set.Status.Groups) != 2 {
		t.Fatalf("groups = %v, want the healthy replica kept beside the new one", set.Status.Groups)
	}
	if set.Status.Groups[0].Index != 0 || set.Status.Groups[0].Phase != irov1alpha1.PhaseServing {
		t.Errorf("replica 0 = %+v, want it untouched", set.Status.Groups[0])
	}
	if set.Status.Groups[1].Index != 1 || set.Status.Groups[1].Phase != irov1alpha1.PhaseRecovering {
		t.Errorf("replica 1 = %+v, want the saved record", set.Status.Groups[1])
	}
	if set.Status.Target == nil || set.Status.ObservedReplicas != 2 || set.Status.ObservedGeneration != 1 {
		t.Errorf("status = %+v, want the set-level fields kept", set.Status)
	}
}

func TestStatusStoreRefusesAnEntryAnotherWriterMoved(t *testing.T) {
	writer := fake.NewClientBuilder().WithScheme(storeScheme(t)).
		WithStatusSubresource(&irov1alpha1.EngineGroupSet{}).WithObjects(storeSet()).Build()
	key := types.NamespacedName{Namespace: "llm-d", Name: "dsv4-decode"}
	reader := newStatusStore(writer, writer, key, 0)
	if _, err := reader.Load(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Another writer, holding the same entry, saves first.
	other := newStatusStore(writer, writer, key, 0)
	if _, err := other.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	moved := &Record{Phase: Recovering, Members: map[engine.MemberID]MemberState{}}
	if err := other.Save(t.Context(), moved); err != nil {
		t.Fatal(err)
	}

	mine := &Record{Phase: Serving, Members: map[engine.MemberID]MemberState{}}
	if err := reader.Save(t.Context(), mine); !errors.Is(err, ErrConflict) {
		t.Fatalf("save = %v, want a conflict", err)
	}
}

func TestStatusStoreLetsEachReplicaSaveInTurn(t *testing.T) {
	writer := fake.NewClientBuilder().WithScheme(storeScheme(t)).
		WithStatusSubresource(&irov1alpha1.EngineGroupSet{}).WithObjects(storeSet()).Build()
	key := types.NamespacedName{Namespace: "llm-d", Name: "dsv4-decode"}
	first := newStatusStore(writer, writer, key, 0)
	second := newStatusStore(writer, writer, key, 1)
	if _, err := first.Load(t.Context()); err != nil && !errors.Is(err, ErrNoRecord) {
		t.Fatal(err)
	}
	if _, err := second.Load(t.Context()); err != nil && !errors.Is(err, ErrNoRecord) {
		t.Fatal(err)
	}

	record := &Record{Phase: Recovering, Members: map[engine.MemberID]MemberState{}}
	if err := first.Save(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	// The object's version moved, but this replica's own entry did not.
	if err := second.Save(t.Context(), record); err != nil {
		t.Fatalf("second replica save = %v, want it to write its own entry", err)
	}
}

func TestStatusStoreKeepsTheEntriesInIndexOrder(t *testing.T) {
	set := storeSet()
	set.Status.Groups = nil
	client := fake.NewClientBuilder().WithScheme(storeScheme(t)).
		WithStatusSubresource(&irov1alpha1.EngineGroupSet{}).WithObjects(set).Build()
	key := types.NamespacedName{Namespace: "llm-d", Name: "dsv4-decode"}

	for _, index := range []int32{2, 0, 1} {
		store := newStatusStore(client, client, key, index)
		if _, err := store.Load(t.Context()); err != nil && !errors.Is(err, ErrNoRecord) {
			t.Fatal(err)
		}
		record := &Record{Phase: Serving, Members: map[engine.MemberID]MemberState{}}
		if err := store.Save(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}

	current := &irov1alpha1.EngineGroupSet{}
	if err := client.Get(t.Context(), key, current); err != nil {
		t.Fatal(err)
	}
	for at, group := range current.Status.Groups {
		if group.Index != int32(at) { //nolint:gosec // The number of replicas is small.
			t.Fatalf("groups = %v, want them sorted by index", current.Status.Groups)
		}
	}
}
