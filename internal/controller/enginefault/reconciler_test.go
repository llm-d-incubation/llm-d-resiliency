// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//nolint:testpackage // The reconciler's session map is unexported.
package enginefault

import (
	"context"
	"flag"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	irov1alpha1 "github.com/llm-d/llm-d-resiliency-operator/api/v1alpha1"
	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

type engineFactoryKind struct{ eng engine.Engine }

func (engineFactoryKind) BindFlags(*flag.FlagSet) {}
func (factory engineFactoryKind) New() (engine.Engine, error) {
	return factory.eng, nil
}

type workloadFactoryKind struct{ wl workload.Workload }

func (workloadFactoryKind) BindFlags(*flag.FlagSet)    {}
func (workloadFactoryKind) Sources() []workload.Source { return nil }
func (factory workloadFactoryKind) New(client.Reader, client.Client, workload.GroupOptions) (workload.Workload, error) {
	return factory.wl, nil
}

func reconcilerFor(t *testing.T, objects ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := irov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&irov1alpha1.EngineGroupSet{}).WithObjects(objects...).Build()
	return &Reconciler{
		Reader:    cl,
		Writer:    cl,
		Engines:   map[string]EngineFactory{"kind": engineFactoryKind{eng: &kindEngine{}}},
		Workloads: map[string]WorkloadFactory{"kind": workloadFactoryKind{wl: &kindWorkload{pods: kindPods()}}},
		Policies:  Policies{Reader: cl, Name: "iro-ft-policies"},
		Recorder:  &kindRecorder{},
	}, cl
}

func reconcilerSet() *irov1alpha1.EngineGroupSet {
	return &irov1alpha1.EngineGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "dsv4-decode", Namespace: "llm-d"},
		Spec: irov1alpha1.EngineGroupSetSpec{
			Workload: "kind",
			Engine:   "kind",
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"llm-d.ai/deployment": "deepseek_v4_serving"}},
		},
	}
}

// reportSet delivers the observation the observer would report, freshly read.
func reportSet(t *testing.T, reconciler *Reconciler, set *irov1alpha1.EngineGroupSet) {
	t.Helper()
	report(t, reconciler, set, time.Now())
}

func report(t *testing.T, reconciler *Reconciler, set *irov1alpha1.EngineGroupSet, at time.Time) {
	t.Helper()
	factory, ok := reconciler.Engines[set.Spec.Engine]
	if !ok {
		return
	}
	eng, err := factory.New()
	if err != nil {
		t.Fatal(err)
	}
	wl, err := reconciler.Workloads[set.Spec.Workload].New(nil, nil, workload.GroupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	discovery, err := wl.Discover(t.Context())
	if err != nil {
		return
	}
	var pods []workload.Pod
	for index := range discovery.Groups {
		pods = append(pods, discovery.Groups[index].Pods...)
	}
	reconciler.Report(client.ObjectKeyFromObject(set), eng.Observe(t.Context(), pods), at)
}

func reconcileSet(t *testing.T, reconciler *Reconciler, set *irov1alpha1.EngineGroupSet) ctrl.Result {
	t.Helper()
	reportSet(t, reconciler, set)
	result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(set)})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func statusOf(t *testing.T, reader client.Client, set *irov1alpha1.EngineGroupSet) *irov1alpha1.EngineGroupSet {
	t.Helper()
	current := &irov1alpha1.EngineGroupSet{}
	if err := reader.Get(t.Context(), client.ObjectKeyFromObject(set), current); err != nil {
		t.Fatal(err)
	}
	return current
}

func TestReconcilerServesOneReplicaInTheStatus(t *testing.T) {
	reconciler, reader := reconcilerFor(t, reconcilerSet())
	set := reconcilerSet()

	result := reconcileSet(t, reconciler, set)
	if result.RequeueAfter != Defaults().ReconcileAfter {
		t.Fatalf("requeue after %s, want %s", result.RequeueAfter, Defaults().ReconcileAfter)
	}

	current := statusOf(t, reader, set)
	if current.Status.ObservedReplicas != 1 || current.Status.ObservedGeneration != current.Generation {
		t.Fatalf("status = %+v, want one replica and the generation read", current.Status)
	}
	if len(current.Status.Groups) != 1 || current.Status.Groups[0].Phase != irov1alpha1.PhaseServing {
		t.Fatalf("groups = %+v, want one serving replica", current.Status.Groups)
	}
	if len(current.Status.Groups[0].Members) != 2 {
		t.Errorf("members = %+v, want the two admitted members written to the record", current.Status.Groups[0].Members)
	}
	if condition := findCondition(current.Status.Conditions, irov1alpha1.ConditionReady); condition == nil ||
		condition.Status != metav1.ConditionTrue {
		t.Errorf("conditions = %+v, want Ready true", current.Status.Conditions)
	}
}

func TestReconcilerWritesNothingWhenNothingChanged(t *testing.T) {
	reconciler, reader := reconcilerFor(t, reconcilerSet())
	set := reconcilerSet()
	reconcileSet(t, reconciler, set)
	first := statusOf(t, reader, set)

	reconcileSet(t, reconciler, set)
	second := statusOf(t, reader, set)

	if first.ResourceVersion != second.ResourceVersion {
		t.Fatalf("version %s then %s, want no write on a quiet reconcile", first.ResourceVersion, second.ResourceVersion)
	}
}

func TestReconcilerRejectsAnUnknownPlugin(t *testing.T) {
	set := reconcilerSet()
	set.Spec.Engine = "missing"
	reconciler, reader := reconcilerFor(t, set)

	reconcileSet(t, reconciler, set)

	current := statusOf(t, reader, set)
	condition := findCondition(current.Status.Conditions, irov1alpha1.ConditionAccepted)
	if condition == nil || condition.Reason != "UnsupportedPlugin" {
		t.Fatalf("conditions = %+v, want Accepted false with UnsupportedPlugin", current.Status.Conditions)
	}
	if len(current.Status.Groups) != 0 {
		t.Errorf("groups = %+v, want no replica entry for a rejected spec", current.Status.Groups)
	}
	if len(reconciler.sessions) != 0 {
		t.Errorf("sessions = %d, want none", len(reconciler.sessions))
	}
}

func TestReconcilerStopsTheSessionOnDeletion(t *testing.T) {
	set := reconcilerSet()
	set.Finalizers = []string{"test"}
	reconciler, reader := reconcilerFor(t, set)
	reconcileSet(t, reconciler, set)
	if len(reconciler.sessions) != 1 {
		t.Fatalf("sessions = %d, want one", len(reconciler.sessions))
	}

	// The finalizer keeps the object, so the reconcile sees a deletion timestamp.
	if err := reader.Delete(t.Context(), set); err != nil {
		t.Fatal(err)
	}
	reconcileSet(t, reconciler, set)

	if len(reconciler.sessions) != 0 {
		t.Fatalf("sessions = %d, want the session stopped", len(reconciler.sessions))
	}
}

func TestMergeConditionsKeepsTheTransitionTime(t *testing.T) {
	since := metav1.NewTime(metav1.Now().Add(-time.Hour))
	have := []metav1.Condition{{
		Type: irov1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Serving",
		LastTransitionTime: since,
	}}
	want := []metav1.Condition{{
		Type: irov1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Serving",
	}}
	merged, changed := mergeConditions(have, want)
	if changed {
		t.Error("a condition that did not change reported a change")
	}
	if !merged[0].LastTransitionTime.Equal(&since) {
		t.Errorf("transition time %v, want %v kept", merged[0].LastTransitionTime, since)
	}

	want[0].Status = metav1.ConditionFalse
	merged, changed = mergeConditions(have, want)
	if !changed || merged[0].Status != metav1.ConditionFalse {
		t.Error("a changed condition was not reported")
	}
	if merged[0].LastTransitionTime.Equal(&since) {
		t.Error("the transition time of a changed condition was kept")
	}
}

// twoReplicaWorkload reports two replicas of the same target, or one when it is scaled down.
type twoReplicaWorkload struct {
	kindWorkload
	replicas int
}

func (wl *twoReplicaWorkload) Discover(context.Context) (workload.Discovery, error) {
	groups := []workload.Group{
		{Index: 0, Pods: []workload.Pod{
			{Name: "p0", UID: "u0", Identity: "p0", State: workload.PodReady},
		}},
	}
	if wl.replicas != 1 {
		groups = append(groups, workload.Group{Index: 1, Pods: []workload.Pod{
			{Name: "p1", UID: "u1", Identity: "p1", State: workload.PodReady},
		}})
	}
	return workload.Discovery{Target: workload.Target{Name: "target", UID: "t1"}, Groups: groups}, nil
}

func TestReconcilerStepsEveryReplica(t *testing.T) {
	reconciler, reader := reconcilerFor(t, reconcilerSet())
	reconciler.Workloads = map[string]WorkloadFactory{
		"kind": workloadFactoryKind{wl: &twoReplicaWorkload{replicas: 2}},
	}
	set := reconcilerSet()

	reconcileSet(t, reconciler, set)

	current := statusOf(t, reader, set)
	if current.Status.ObservedReplicas != 2 {
		t.Fatalf("observedReplicas = %d, want one per replica", current.Status.ObservedReplicas)
	}
	if len(current.Status.Groups) != 2 {
		t.Fatalf("groups = %+v, want one entry per replica", current.Status.Groups)
	}
	for number, group := range current.Status.Groups {
		if group.Index != int32(number) || group.Phase != irov1alpha1.PhaseServing { //nolint:gosec // Two replicas.
			t.Errorf("group %d = %+v, want it serving under its own index", number, group)
		}
		if len(group.Members) != 1 {
			t.Errorf("group %d has %d members, want its own", number, len(group.Members))
		}
	}
}

func TestReconcilerWritesTheMatchedTarget(t *testing.T) {
	reconciler, reader := reconcilerFor(t, reconcilerSet())
	set := reconcilerSet()

	reconcileSet(t, reconciler, set)

	current := statusOf(t, reader, set)
	if current.Status.Target == nil {
		t.Fatal("no target in the status, want the object the selector matched")
	}
	if current.Status.Target.Name != "kind" || current.Status.Target.UID != "k1" {
		t.Errorf("target = %+v, want the workload's own report", current.Status.Target)
	}
}

func TestReconcilerReportsAnUnreadableTarget(t *testing.T) {
	reconciler, reader := reconcilerFor(t, reconcilerSet())
	reconciler.Workloads = map[string]WorkloadFactory{"kind": workloadFactoryKind{wl: &missingTargetWorkload{}}}
	set := reconcilerSet()

	reconcileSet(t, reconciler, set)

	current := statusOf(t, reader, set)
	if len(current.Status.Groups) != 0 {
		t.Fatalf("groups = %+v, want no entry while the target cannot be read", current.Status.Groups)
	}
	if current.ResourceVersion == "" {
		t.Fatal("the object was not written")
	}
}

// missingTargetWorkload fails every read, which is the workload API refusing to report the group.
type missingTargetWorkload struct{ kindWorkload }

func (*missingTargetWorkload) Discover(context.Context) (workload.Discovery, error) {
	return workload.Discovery{}, workload.ErrNoTarget
}

func TestReconcilerTakesTheWaitsFromThePolicy(t *testing.T) {
	set := reconcilerSet()
	set.Spec.Policy = "decode"
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "iro-ft-policies", Namespace: "llm-d"},
		Data:       map[string]string{"decode": "diagnosisTimeout: 20s\nreconcileAfter: 1s"},
	}
	reconciler, reader := reconcilerFor(t, set, configMap)

	result := reconcileSet(t, reconciler, set)

	if result.RequeueAfter != time.Second {
		t.Errorf("requeue after %s, want the policy's reconcileAfter", result.RequeueAfter)
	}
	session, ok := reconciler.sessions[client.ObjectKeyFromObject(set)]
	if !ok {
		t.Fatal("no session, want one")
	}
	if session.config.DiagnosisTimeout != 20*time.Second {
		t.Errorf("diagnosisTimeout = %s, want the policy's value", session.config.DiagnosisTimeout)
	}
	_ = reader
}

func TestReconcilerRebuildsASessionWhosePolicyChanged(t *testing.T) {
	set := reconcilerSet()
	set.Spec.Policy = "decode"
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "iro-ft-policies", Namespace: "llm-d"},
		Data:       map[string]string{"decode": "diagnosisTimeout: 20s"},
	}
	reconciler, reader := reconcilerFor(t, set, configMap)
	reconcileSet(t, reconciler, set)
	first := reconciler.sessions[client.ObjectKeyFromObject(set)]

	configMap.Data["decode"] = "diagnosisTimeout: 30s"
	if err := reader.Update(t.Context(), configMap); err != nil {
		t.Fatal(err)
	}
	reconcileSet(t, reconciler, set)
	second := reconciler.sessions[client.ObjectKeyFromObject(set)]

	if second == first {
		t.Fatal("the session was reused, want a new one for the new policy")
	}
	if second.config.DiagnosisTimeout != 30*time.Second {
		t.Errorf("diagnosisTimeout = %s, want the new value", second.config.DiagnosisTimeout)
	}
}

func TestReconcilerActsOnNothingWithoutAFreshReport(t *testing.T) {
	for _, test := range []struct {
		name   string
		report func(t *testing.T, reconciler *Reconciler, set *irov1alpha1.EngineGroupSet)
	}{
		{"no report", func(*testing.T, *Reconciler, *irov1alpha1.EngineGroupSet) {}},
		{"stale report", func(t *testing.T, reconciler *Reconciler, set *irov1alpha1.EngineGroupSet) {
			t.Helper()
			report(t, reconciler, set, time.Now().Add(-time.Minute))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			reconciler, reader := reconcilerFor(t, reconcilerSet())
			set := reconcilerSet()
			test.report(t, reconciler, set)

			reconcileSetWithoutReport(t, reconciler, set)

			current := statusOf(t, reader, set)
			if len(current.Status.Groups) != 1 {
				t.Fatalf("groups = %+v, want the replica's entry", current.Status.Groups)
			}
			group := current.Status.Groups[0]
			if group.UnseenSince == nil {
				t.Error("no unseenSince, want the record to say the members could not be read")
			}
			if len(group.Members) != 0 || group.Plan != nil {
				t.Errorf("group = %+v, want no member and no plan while the members cannot be read", group)
			}
		})
	}
}

func reconcileSetWithoutReport(t *testing.T, reconciler *Reconciler, set *irov1alpha1.EngineGroupSet) {
	t.Helper()
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(set)}); err != nil {
		t.Fatal(err)
	}
}

func TestSetsForSelectsByLabel(t *testing.T) {
	decode := reconcilerSet()
	prefill := reconcilerSet()
	prefill.Name = "dsv4-prefill"
	prefill.Spec.Selector = metav1.LabelSelector{MatchLabels: map[string]string{"llm-d.ai/role": "prefill"}}
	reconciler, _ := reconcilerFor(t, decode, prefill)

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "llm-d", Name: "dsv4-decode-0",
		Labels: map[string]string{"llm-d.ai/deployment": "deepseek_v4_serving"},
	}}
	requests := reconciler.setsFor(t.Context(), pod)
	if len(requests) != 1 || requests[0].Name != decode.Name {
		t.Fatalf("requests = %v, want only the set that selects this Pod", requests)
	}

	unrelated := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "llm-d", Name: "other-0", Labels: map[string]string{"llm-d.ai/deployment": "glm_5_3"},
	}}
	if got := reconciler.setsFor(t.Context(), unrelated); len(got) != 0 {
		t.Fatalf("requests = %v, want none for a Pod no set selects", got)
	}
}

func TestPolicyChangedEnqueuesEverySet(t *testing.T) {
	reconciler, _ := reconcilerFor(t, reconcilerSet())
	requests := reconciler.policyChanged(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "llm-d", Name: "iro-ft-policies"},
	})
	if len(requests) != 1 {
		t.Fatalf("requests = %v, want every set enqueued", requests)
	}
}

func TestReconcilerDropsTheEntryOfAReplicaThatLeft(t *testing.T) {
	set := reconcilerSet()
	workloads := &twoReplicaWorkload{replicas: 2}
	reconciler, reader := reconcilerFor(t, set)
	reconciler.Workloads = map[string]WorkloadFactory{"kind": workloadFactoryKind{wl: workloads}}

	reconcileSet(t, reconciler, set)
	if current := statusOf(t, reader, set); len(current.Status.Groups) != 2 {
		t.Fatalf("groups = %d, want one entry per replica", len(current.Status.Groups))
	}

	workloads.replicas = 1
	reconcileSet(t, reconciler, set)

	current := statusOf(t, reader, set)
	if current.Status.ObservedReplicas != 1 {
		t.Errorf("observedReplicas = %d, want one", current.Status.ObservedReplicas)
	}
	if len(current.Status.Groups) != 1 || current.Status.Groups[0].Index != 0 {
		t.Fatalf("groups = %+v, want only the replica that is still there", current.Status.Groups)
	}
}

func TestConditionsReportServingBelowFull(t *testing.T) {
	set := reconcilerSet()
	set.Generation = 1
	set.Status.Groups = []irov1alpha1.GroupStatus{{
		Index: 0, Phase: irov1alpha1.PhaseServing,
		Pods: []irov1alpha1.PodStatus{{Name: "pod-0", UID: "u0", Identity: "p0"}},
		Members: []irov1alpha1.MemberStatus{
			{ID: "dp0@p0", State: irov1alpha1.MemberAdmitted},
			{ID: "dp1@p0", State: irov1alpha1.MemberExcluded},
		},
	}}

	conditions := conditionsOf(set)
	if got := findCondition(conditions, irov1alpha1.ConditionReady); got == nil || got.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v, want true: the replica serves", got)
	}
	degraded := findCondition(conditions, irov1alpha1.ConditionDegraded)
	if degraded == nil || degraded.Status != metav1.ConditionTrue || degraded.Reason != "BelowFull" {
		t.Fatalf("Degraded = %+v, want true with BelowFull", degraded)
	}
	if degraded.Message != "replica 0: dp1@p0 is excluded" {
		t.Errorf("message = %q, want it to name the excluded member", degraded.Message)
	}

	// Every member admitted: full again.
	set.Status.Groups[0].Members[1].State = irov1alpha1.MemberAdmitted
	degraded = findCondition(conditionsOf(set), irov1alpha1.ConditionDegraded)
	if degraded == nil || degraded.Status != metav1.ConditionFalse || degraded.Reason != "Full" {
		t.Fatalf("Degraded = %+v, want false with Full once every member is admitted", degraded)
	}

	// A Pod with no member of its own is below full too.
	set.Status.Groups[0].Pods = append(set.Status.Groups[0].Pods,
		irov1alpha1.PodStatus{Name: "pod-1", UID: "u1", Identity: "p1"})
	degraded = findCondition(conditionsOf(set), irov1alpha1.ConditionDegraded)
	if degraded == nil || degraded.Status != metav1.ConditionTrue || degraded.Reason != "BelowFull" {
		t.Fatalf("Degraded = %+v, want true with BelowFull for a Pod without a member", degraded)
	}
}
