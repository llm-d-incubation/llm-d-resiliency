// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault

import (
	"context"
	"reflect"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	irov1alpha1 "github.com/llm-d/llm-d-resiliency-operator/api/v1alpha1"
)

// statusStore keeps one replica's record in the status of its EngineGroupSet. Reads go to the API reader, because
// a cached copy could be older than the record this store wrote.
type statusStore struct {
	reader client.Reader
	writer client.Client
	key    types.NamespacedName
	index  int32
	// last is this replica's entry as the store last read or wrote it. A save whose fresh entry differs from it
	// lost the entry to another writer; another replica's entry changing is not this store's business.
	last *irov1alpha1.GroupStatus
}

func newStatusStore(reader client.Reader, writer client.Client, key types.NamespacedName, index int32) *statusStore {
	return &statusStore{reader: reader, writer: writer, key: key, index: index}
}

func (store *statusStore) Load(ctx context.Context) (*Record, error) {
	set := &irov1alpha1.EngineGroupSet{}
	if err := store.reader.Get(ctx, store.key, set); err != nil {
		return nil, err
	}
	at := groupAt(set, store.index)
	if at < 0 {
		return nil, ErrNoRecord
	}
	store.last = set.Status.Groups[at].DeepCopy()
	return groupRecord(&set.Status.Groups[at]), nil
}

func (store *statusStore) Save(ctx context.Context, record *Record) error {
	set := &irov1alpha1.EngineGroupSet{}
	if err := store.reader.Get(ctx, store.key, set); err != nil {
		return err
	}
	if at := groupAt(set, store.index); at >= 0 && store.last != nil && !reflect.DeepEqual(&set.Status.Groups[at], store.last) {
		return ErrConflict
	}
	if at := groupAt(set, store.index); at < 0 {
		set.Status.Groups = append(set.Status.Groups, groupStatus(store.index, record))
		slices.SortFunc(set.Status.Groups, func(left, right irov1alpha1.GroupStatus) int {
			return int(left.Index) - int(right.Index)
		})
	} else {
		set.Status.Groups[at] = groupStatus(store.index, record)
	}
	if err := store.writer.Status().Update(ctx, set); err != nil {
		if apierrors.IsConflict(err) {
			return ErrConflict
		}
		return err
	}
	if at := groupAt(set, store.index); at >= 0 {
		store.last = set.Status.Groups[at].DeepCopy()
	}
	return nil
}

// groupAt is the position of this replica's entry, or -1 when it has none.
func groupAt(set *irov1alpha1.EngineGroupSet, index int32) int {
	return slices.IndexFunc(set.Status.Groups, func(group irov1alpha1.GroupStatus) bool {
		return group.Index == index
	})
}
