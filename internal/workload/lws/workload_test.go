// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//nolint:testpackage // The test builds the workload from its unexported Kubernetes clients.
package lws

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func testPod(annotations map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "ns", Name: "pod-0", UID: types.UID("u1"), Annotations: annotations,
	}}
}

func TestActivePortsOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		value     *string
		wantPorts []int
		wantSet   bool
	}{
		{name: "absent", wantPorts: nil, wantSet: false},
		{name: "empty", value: ptr(""), wantPorts: []int{}, wantSet: true},
		{name: "sorted and compacted", value: ptr("8002, 8000,8001,8001"), wantPorts: []int{8000, 8001, 8002}, wantSet: true},
		{name: "not a number", value: ptr("8000,abc"), wantPorts: nil, wantSet: false},
		{name: "out of range", value: ptr("0"), wantPorts: nil, wantSet: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			pod := testPod(nil)
			if test.value != nil {
				pod.Annotations = map[string]string{activePortsAnnotation: *test.value}
			}
			ports, set := activePortsOf(pod)
			if set != test.wantSet || !slices.Equal(ports, test.wantPorts) {
				t.Fatalf("ports %v set %t, want %v set %t", ports, set, test.wantPorts, test.wantSet)
			}
		})
	}
}

func ptr(value string) *string { return &value }

func TestSetActivePortsWritesSortedPorts(t *testing.T) {
	t.Parallel()
	apiClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testPod(nil)).Build()
	wl := &Workload{
		reader: apiClient, writer: apiClient, namespace: "ns",
		target: workload.Target{Name: "group"},
	}

	err := wl.SetActivePorts(t.Context(), workload.PodRef{Name: "pod-0", UID: "u1"}, []int{8002, 8000, 8001, 8001})
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{}
	if err := apiClient.Get(t.Context(), client.ObjectKeyFromObject(testPod(nil)), pod); err != nil {
		t.Fatal(err)
	}
	if got := pod.Annotations[activePortsAnnotation]; got != "8000,8001,8002" {
		t.Fatalf("annotation %q, want sorted ports", got)
	}
}

func TestSetActivePortsIsIdempotent(t *testing.T) {
	t.Parallel()
	pod := testPod(nil)
	apiClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	wl := &Workload{
		reader: apiClient, writer: apiClient, namespace: "ns",
		target: workload.Target{Name: "group"},
	}
	ref := workload.PodRef{Name: "pod-0", UID: "u1"}
	if err := wl.SetActivePorts(t.Context(), ref, []int{8000}); err != nil {
		t.Fatal(err)
	}
	before := &corev1.Pod{}
	if err := apiClient.Get(t.Context(), client.ObjectKeyFromObject(pod), before); err != nil {
		t.Fatal(err)
	}
	if err := wl.SetActivePorts(t.Context(), ref, []int{8000}); err != nil {
		t.Fatal(err)
	}
	after := &corev1.Pod{}
	if err := apiClient.Get(t.Context(), client.ObjectKeyFromObject(pod), after); err != nil {
		t.Fatal(err)
	}
	if before.ResourceVersion != after.ResourceVersion {
		t.Fatalf("second call rewrote the Pod: %s -> %s", before.ResourceVersion, after.ResourceVersion)
	}
}

func TestSetActivePortsClosesWithEmptyList(t *testing.T) {
	t.Parallel()
	pod := testPod(map[string]string{activePortsAnnotation: "8000"})
	apiClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	wl := &Workload{
		reader: apiClient, writer: apiClient, namespace: "ns",
		target: workload.Target{Name: "group"},
	}

	if err := wl.SetActivePorts(t.Context(), workload.PodRef{Name: "pod-0", UID: "u1"}, nil); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Pod{}
	if err := apiClient.Get(t.Context(), client.ObjectKeyFromObject(pod), got); err != nil {
		t.Fatal(err)
	}
	if value, ok := got.Annotations[activePortsAnnotation]; !ok || value != "" {
		t.Fatalf("annotation %q present %t, want an empty value", value, ok)
	}
}

func TestSetActivePortsClosesUnannotatedPod(t *testing.T) {
	t.Parallel()
	pod := testPod(nil)
	apiClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	wl := &Workload{
		reader: apiClient, writer: apiClient, namespace: "ns",
		target: workload.Target{Name: "group"},
	}

	if err := wl.SetActivePorts(t.Context(), workload.PodRef{Name: "pod-0", UID: "u1"}, nil); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Pod{}
	if err := apiClient.Get(t.Context(), client.ObjectKeyFromObject(pod), got); err != nil {
		t.Fatal(err)
	}
	if value, ok := got.Annotations[activePortsAnnotation]; !ok || value != "" {
		t.Fatalf("annotation %q present %t, want an explicit empty value", value, ok)
	}
}

func TestSetActivePortsIgnoresReplacement(t *testing.T) {
	t.Parallel()
	pod := testPod(nil)
	apiClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	wl := &Workload{
		reader: apiClient, writer: apiClient, namespace: "ns",
		target: workload.Target{Name: "group"},
	}

	if err := wl.SetActivePorts(t.Context(), workload.PodRef{Name: "pod-0", UID: "u2"}, []int{8000}); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Pod{}
	if err := apiClient.Get(t.Context(), client.ObjectKeyFromObject(pod), got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Annotations[activePortsAnnotation]; ok {
		t.Fatal("a late call wrote the replacement Pod")
	}
}

func TestSetActivePortsIgnoresMissingPod(t *testing.T) {
	t.Parallel()
	apiClient := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	wl := &Workload{
		reader: apiClient, writer: apiClient, namespace: "ns",
		target: workload.Target{Name: "group"},
	}

	if err := wl.SetActivePorts(t.Context(), workload.PodRef{Name: "gone", UID: "u1"}, []int{8000}); err != nil {
		t.Fatal(err)
	}
}

func TestSetActivePortsTreatsConflictAsDone(t *testing.T) {
	t.Parallel()
	pod := testPod(nil)
	apiClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "pod-0", errors.New("conflict"))
		},
	}).Build()
	wl := &Workload{
		reader: apiClient, writer: apiClient, namespace: "ns",
		target: workload.Target{Name: "group"},
	}

	if err := wl.SetActivePorts(t.Context(), workload.PodRef{Name: "pod-0", UID: "u1"}, []int{8000}); err != nil {
		t.Fatal(err)
	}
}

func TestSetActivePortsRejectsInvalidPort(t *testing.T) {
	t.Parallel()
	apiClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testPod(nil)).Build()
	wl := &Workload{
		reader: apiClient, writer: apiClient, namespace: "ns",
		target: workload.Target{Name: "group"},
	}

	if err := wl.SetActivePorts(t.Context(), workload.PodRef{Name: "pod-0", UID: "u1"}, []int{0}); err == nil {
		t.Fatal("want an error for port 0")
	}
}

func targetLWS(t *testing.T, replicas int64) *unstructured.Unstructured {
	t.Helper()
	set := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "leaderworkerset.x-k8s.io/v1",
		"kind":       "LeaderWorkerSet",
		"metadata": map[string]any{
			"name": "llm", "namespace": "ns", "uid": "l1",
			"labels": map[string]any{"llm-d.ai/deployment": "deepseek_v4_serving"},
		},
		"spec": map[string]any{
			"replicas":      replicas,
			"groupIdentity": "Ordinal",
			"leaderWorkerTemplate": map[string]any{
				"size":          int64(2),
				"restartPolicy": "None",
			},
		},
	}}
	return set
}

func targetPod(name, uid string, group, worker int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns", Name: name, UID: types.UID(uid),
			Labels: map[string]string{
				labelPrefix + "name":         "llm",
				labelPrefix + "group-index":  strconv.Itoa(group),
				labelPrefix + "worker-index": strconv.Itoa(worker),
			},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "engine"}}},
		Status: corev1.PodStatus{PodIP: "10.0.0." + uid},
	}
}

func discover(t *testing.T, objects ...client.Object) []workload.Group {
	t.Helper()
	reader := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()
	lws := &Workload{
		reader: reader, writer: reader, namespace: "ns",
		selector: labels.SelectorFromSet(labels.Set{"llm-d.ai/deployment": "deepseek_v4_serving"}),
	}
	discovery, err := lws.Discover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if discovery.Target.Name != "llm" || discovery.Target.UID != "l1" {
		t.Fatalf("target = %+v, want the object the selector matched", discovery.Target)
	}
	return discovery.Groups
}

func TestDiscoverReportsEveryReplica(t *testing.T) {
	t.Parallel()
	groups := discover(t, targetLWS(t, 2),
		targetPod("llm-0", "1", 0, 0), targetPod("llm-0-1", "2", 0, 1),
		targetPod("llm-1", "3", 1, 0), targetPod("llm-1-1", "4", 1, 1),
	)
	if len(groups) != 2 {
		t.Fatalf("groups = %d, want one per replica", len(groups))
	}
	for number, group := range groups {
		if group.Index != int32(number) { //nolint:gosec // Two replicas.
			t.Errorf("group %d has index %d", number, group.Index)
		}
		if len(group.Pods) != 2 {
			t.Fatalf("group %d has %d Pods, want two", number, len(group.Pods))
		}
		if group.Pods[0].Name != lwsPodName(number, 0) || group.Pods[1].Name != lwsPodName(number, 1) {
			t.Errorf("group %d Pods = %v, want them in worker order", number, group.Pods)
		}
		if group.Recreating {
			t.Errorf("group %d is recreating, want steady", number)
		}
	}
}

func TestDiscoverReportsAReplicaWithoutPods(t *testing.T) {
	t.Parallel()
	groups := discover(t, targetLWS(t, 2), targetPod("llm-0", "1", 0, 0), targetPod("llm-0-1", "2", 0, 1))
	if len(groups) != 2 {
		t.Fatalf("groups = %d, want the replica that has no Pods yet", len(groups))
	}
	if len(groups[1].Pods) != 0 || groups[1].Index != 1 {
		t.Errorf("group 1 = %+v, want it reported with no Pods", groups[1])
	}
}

func TestDiscoverKeepsTheReplicasItKnowsWhenTheTargetScalesDown(t *testing.T) {
	t.Parallel()
	groups := discover(t, targetLWS(t, 1),
		targetPod("llm-0", "1", 0, 0), targetPod("llm-0-1", "2", 0, 1),
		targetPod("llm-1", "3", 1, 0),
	)
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want the replica count of the target", len(groups))
	}
}

func lwsPodName(group, worker int) string {
	name := "llm-" + strconv.Itoa(group)
	if worker == 0 {
		return name
	}
	return name + "-" + strconv.Itoa(worker)
}

func TestPodChangedPassesOnlyRelevantChanges(t *testing.T) {
	t.Parallel()
	selector := labels.SelectorFromSet(labels.Set{"leaderworkerset.sigs.k8s.io/name": "dsv4-decode"})
	check := podChanged(selector)
	pod := func(labels map[string]string, phase corev1.PodPhase, restarts int32) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Labels: labels},
			Status: corev1.PodStatus{
				Phase:             phase,
				ContainerStatuses: []corev1.ContainerStatus{{RestartCount: restarts}},
			},
		}
	}
	labelled := map[string]string{"leaderworkerset.sigs.k8s.io/name": "dsv4-decode"}

	if check.Update(event.UpdateEvent{
		ObjectOld: pod(labelled, corev1.PodRunning, 0),
		ObjectNew: pod(labelled, corev1.PodRunning, 0),
	}) {
		t.Error("an unchanged Pod was passed")
	}
	if !check.Update(event.UpdateEvent{
		ObjectOld: pod(labelled, corev1.PodRunning, 0),
		ObjectNew: pod(labelled, corev1.PodRunning, 1),
	}) {
		t.Error("a restarted container was not passed")
	}
	if !check.Update(event.UpdateEvent{
		ObjectOld: pod(labelled, corev1.PodRunning, 0),
		ObjectNew: pod(labelled, corev1.PodFailed, 0),
	}) {
		t.Error("a phase change was not passed")
	}
	if check.Delete(event.DeleteEvent{Object: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}}}) {
		t.Error("a Pod of another target was passed")
	}
	if check.Create(event.CreateEvent{Object: pod(labelled, corev1.PodRunning, 0)}) {
		t.Error("a create was passed, want it ignored")
	}
}

func TestResetRefusesAnyReplicaLeader(t *testing.T) {
	t.Parallel()
	wl := &Workload{target: workload.Target{Name: "dsv4-decode"}}
	err := wl.Reset(t.Context(), []workload.PodRef{{Name: "dsv4-decode-1", UID: "u1"}})
	if !errors.Is(err, workload.ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported for a replica leader", err)
	}
}
