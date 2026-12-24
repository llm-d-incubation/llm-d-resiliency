// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	irov1alpha1 "github.com/llm-d/llm-d-resiliency-operator/api/v1alpha1"
	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

// Reconciler owns the EngineGroupSet objects of one namespace: it resolves each one's target, keeps a session per
// set, and reconciles every replica that is due.
type Reconciler struct {
	// Changed is called when a set's report changed. Setup wires it to the queue.
	Changed   func(types.NamespacedName)
	Reader    client.Reader
	Writer    client.Client
	Engines   map[string]EngineFactory
	Workloads map[string]WorkloadFactory
	Policies  Policies
	Recorder  Recorder
	DryRun    bool
	// ReconcileAfter is the manager-wide fallback, used while a set's policy cannot be read.
	ReconcileAfter time.Duration

	mu       sync.Mutex
	sessions map[types.NamespacedName]*Session
	reports  map[types.NamespacedName]Observation
}

// Observation is the observer's last report for one set, and when it read it.
type Observation struct {
	Observation engine.Observation
	At          time.Time
}

// Report stores one set's observation for the next reconcile. The observer calls it on every tick, and raises its
// own event when the report changed.
func (reconciler *Reconciler) Report(set types.NamespacedName, observation engine.Observation, now time.Time) {
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()
	if reconciler.reports == nil {
		reconciler.reports = map[types.NamespacedName]Observation{}
	}
	reconciler.reports[set] = Observation{Observation: observation, At: now}
}

// report is the last observation for a set, and whether it is fresh enough to act on.
func (reconciler *Reconciler) report(key types.NamespacedName, now time.Time) (engine.Observation, bool) {
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()
	report, ok := reconciler.reports[key]
	if !ok || now.Sub(report.At) > 2*Defaults().PollInterval {
		return engine.Observation{}, false
	}
	return report.Observation, true
}

func (reconciler *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	set := &irov1alpha1.EngineGroupSet{}
	if err := reconciler.Reader.Get(ctx, req.NamespacedName, set); err != nil {
		if apierrors.IsNotFound(err) {
			reconciler.stop(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !set.DeletionTimestamp.IsZero() {
		reconciler.stop(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	session, rejected := reconciler.sessionFor(ctx, set)
	if rejected != nil {
		reconciler.stop(req.NamespacedName)
		reconciler.reject(ctx, set, rejected)
		return ctrl.Result{RequeueAfter: reconciler.after()}, nil
	}
	if err := session.Reconcile(ctx); errors.Is(err, ErrConflict) {
		reconciler.stop(req.NamespacedName)
		return ctrl.Result{RequeueAfter: reconciler.after()}, nil
	} else if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "reconcile a replica", "set", req.NamespacedName)
	}
	session.WriteConditions(ctx)
	return ctrl.Result{RequeueAfter: session.config.ReconcileAfter}, nil
}

// sessionFor returns the session of this set, building it when the set is new or its generation changed.
func (reconciler *Reconciler) sessionFor(
	ctx context.Context, set *irov1alpha1.EngineGroupSet,
) (*Session, []metav1.Condition) {
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()
	if reconciler.sessions == nil {
		reconciler.sessions = map[types.NamespacedName]*Session{}
	}
	key := client.ObjectKeyFromObject(set)
	config, warnings, err := reconciler.Policies.Load(ctx, set.Namespace, set.Spec.Policy)
	if err != nil {
		config = Defaults()
	}
	if reconciler.DryRun {
		config.DryRun = true
	}
	if len(warnings) > 0 {
		ctrl.LoggerFrom(ctx).Info("policy values fell back to the defaults", "set", key, "values", warnings)
	}
	if session, ok := reconciler.sessions[key]; ok && session.generation == set.Generation && session.config == config {
		return session, nil
	}
	session, rejected := reconciler.build(set, config)
	if rejected != nil {
		delete(reconciler.sessions, key)
		return nil, rejected
	}
	reconciler.sessions[key] = session
	return session, nil
}

//nolint:gocritic // The config is read-only and copied into the session.
func (reconciler *Reconciler) build(
	set *irov1alpha1.EngineGroupSet, config Config,
) (*Session, []metav1.Condition) {
	reject := func(reason, message string) []metav1.Condition {
		return []metav1.Condition{{
			Type: irov1alpha1.ConditionAccepted, Status: metav1.ConditionFalse, Reason: reason, Message: message,
			ObservedGeneration: set.Generation,
		}}
	}
	engineFactory, ok := reconciler.Engines[set.Spec.Engine]
	if !ok {
		return nil, reject("UnsupportedPlugin", "no engine plugin "+set.Spec.Engine)
	}
	workloadFactory, ok := reconciler.Workloads[set.Spec.Workload]
	if !ok {
		return nil, reject("UnsupportedPlugin", "no workload plugin "+set.Spec.Workload)
	}
	selector, err := metav1.LabelSelectorAsSelector(&set.Spec.Selector)
	if err != nil {
		return nil, reject("InvalidSpec", err.Error())
	}
	eng, err := engineFactory.New()
	if err != nil {
		return nil, reject("InvalidSpec", err.Error())
	}
	wl, err := workloadFactory.New(reconciler.Reader, reconciler.Writer, workload.GroupOptions{
		Namespace: set.Namespace, Selector: selector,
	})
	if err != nil {
		return nil, reject("InvalidSpec", err.Error())
	}
	session := &Session{
		reconciler: reconciler,
		key:        client.ObjectKeyFromObject(set),
		generation: set.Generation,
		engine:     eng,
		workload:   wl,
		reader:     reconciler.Reader,
		writer:     reconciler.Writer,
		recorder:   reconciler.Recorder,
		config:     config,
		groups:     map[int32]Controller{},
	}
	return session, nil
}

// after is the requeue of a set whose policy could not be read.
func (reconciler *Reconciler) after() time.Duration {
	if reconciler.ReconcileAfter > 0 {
		return reconciler.ReconcileAfter
	}
	return Defaults().ReconcileAfter
}

// setsFor maps an object a workload plugin watches to the sets whose selector matches its labels.
func (reconciler *Reconciler) setsFor(ctx context.Context, object client.Object) []reconcile.Request {
	objectLabels := labels.Set(object.GetLabels())
	sets := &irov1alpha1.EngineGroupSetList{}
	if err := reconciler.Writer.List(ctx, sets, client.InNamespace(object.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list the sets of a changed object", "object", object.GetName())
		return nil
	}
	var requests []reconcile.Request
	for index := range sets.Items {
		selector, err := metav1.LabelSelectorAsSelector(&sets.Items[index].Spec.Selector)
		if err != nil || !selector.Matches(objectLabels) {
			continue
		}
		key := client.ObjectKeyFromObject(&sets.Items[index])
		requests = append(requests, reconcile.Request{NamespacedName: key})
	}
	return requests
}

// policyChanged maps an edit of the policies ConfigMap to every set: each resolves the key it names, and a set
// whose waits did not change is not rebuilt.
func (reconciler *Reconciler) policyChanged(ctx context.Context, _ client.Object) []reconcile.Request {
	sets := &irov1alpha1.EngineGroupSetList{}
	if err := reconciler.Writer.List(ctx, sets); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(sets.Items))
	for index := range sets.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&sets.Items[index]),
		})
	}
	return requests
}

// policyEdited passes an edit of the policies ConfigMap.
func policyEdited(name string) predicate.Predicate {
	return predicate.NewPredicateFuncs(func(object client.Object) bool { return object.GetName() == name })
}

func (reconciler *Reconciler) stop(key types.NamespacedName) {
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()
	delete(reconciler.sessions, key)
}

// reject records a spec the manager will not act on, and leaves the replica entries as they were.
func (reconciler *Reconciler) reject(ctx context.Context, set *irov1alpha1.EngineGroupSet, conditions []metav1.Condition) {
	now := metav1.Now()
	for index := range conditions {
		conditions[index].LastTransitionTime = now
	}
	set.Status.Conditions = conditions
	set.Status.ObservedGeneration = set.Generation
	if err := reconciler.Writer.Status().Update(ctx, set); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "write the set status", "set", client.ObjectKeyFromObject(set))
	}
}

// Session is one set between reconciles: the plugins, the target the selector matched, and one controller per
// replica.
type Session struct {
	reconciler *Reconciler
	key        types.NamespacedName
	generation int64
	target     workload.Target
	engine     engine.Engine
	workload   workload.Workload
	reader     client.Reader
	writer     client.Client
	recorder   Recorder
	config     Config
	groups     map[int32]Controller
}

// Reconcile discovers the target once, then reconciles every replica, one after another, because they share one
// status. A read that fails leaves every replica unseen.
func (session *Session) Reconcile(ctx context.Context) error {
	discovery, err := session.workload.Discover(ctx)
	if err != nil {
		return session.reconcileEach(ctx, nil, engine.Observation{})
	}
	session.target = discovery.Target
	if err := session.sync(ctx, discovery.Groups); err != nil {
		return err
	}
	byIndex := make(map[int32]*workload.Group, len(discovery.Groups))
	for index := range discovery.Groups {
		byIndex[discovery.Groups[index].Index] = &discovery.Groups[index]
	}
	observation, fresh := session.report()
	if !fresh {
		// No report, or one too old: the manager cannot see the members, and acts on nothing.
		return session.reconcileEach(ctx, nil, engine.Observation{})
	}
	return session.reconcileEach(ctx, byIndex, observation)
}

func (session *Session) reconcileEach(
	ctx context.Context, groups map[int32]*workload.Group, observation engine.Observation,
) error {
	for _, index := range slices.Sorted(maps.Keys(session.groups)) {
		group := groups[index]
		if err := session.groups[index].Reconcile(ctx, group, membersOf(observation, group)); err != nil {
			return err
		}
	}
	return nil
}

// membersOf keeps the observation's members that run on this replica's Pods. The engine's own data is keyed by
// member, so it passes through whole.
func membersOf(observation engine.Observation, group *workload.Group) engine.Observation {
	if group == nil {
		return engine.Observation{}
	}
	scoped := engine.Observation{Engine: observation.Engine}
	for index := range observation.Members {
		member := &observation.Members[index]
		if slices.ContainsFunc(group.Pods, func(pod workload.Pod) bool { return pod.UID == member.Pod.UID }) {
			scoped.Members = append(scoped.Members, *member)
		}
	}
	return scoped
}

// sync creates a controller for every replica the target reports, and drops the ones it no longer has.
func (session *Session) sync(ctx context.Context, groups []workload.Group) error {
	for index := range groups {
		number := groups[index].Index
		if _, ok := session.groups[number]; ok {
			continue
		}
		controller, err := New(
			ctx, session.workload, session.engine,
			newStatusStore(session.reader, session.writer, session.key, number),
			session.recorder, session.config,
		)
		if err != nil {
			return err
		}
		session.groups[number] = controller
	}
	present := make(map[int32]bool, len(groups))
	for index := range groups {
		present[groups[index].Index] = true
	}
	for number := range session.groups {
		if !present[number] {
			delete(session.groups, number)
		}
	}
	return nil
}

// report is the set's last observation, and whether it is fresh.
func (session *Session) report() (engine.Observation, bool) {
	return session.reconciler.report(session.key, time.Now())
}

// WriteConditions records what the set as a whole is doing, in one status write, and only when it changed.
func (session *Session) WriteConditions(ctx context.Context) {
	set := &irov1alpha1.EngineGroupSet{}
	if err := session.reader.Get(ctx, session.key, set); err != nil {
		return
	}
	pruned := false
	groups := make([]irov1alpha1.GroupStatus, 0, len(set.Status.Groups))
	for index := range set.Status.Groups {
		if _, ok := session.groups[set.Status.Groups[index].Index]; ok {
			groups = append(groups, set.Status.Groups[index])
		} else {
			pruned = true
		}
	}
	if pruned {
		set.Status.Groups = groups
	}
	desired := conditionsOf(set)
	merged, changed := mergeConditions(set.Status.Conditions, desired)
	if pruned {
		changed = true
	}
	if set.Status.Target == nil || set.Status.Target.UID != session.target.UID {
		changed = true
	}
	replicas := int32(len(session.groups)) //nolint:gosec // A namespace holds far fewer than 2^31 replicas.
	if set.Status.ObservedReplicas != replicas {
		set.Status.ObservedReplicas = replicas
		changed = true
	}
	if set.Status.ObservedGeneration != set.Generation {
		set.Status.ObservedGeneration = set.Generation
		changed = true
	}
	if !changed {
		return
	}
	set.Status.Conditions = merged
	set.Status.Target = &irov1alpha1.TargetStatus{Name: session.target.Name, UID: session.target.UID}
	if err := session.writer.Status().Update(ctx, set); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "write the set conditions", "set", session.key)
	}
}

// mergeConditions keeps the transition time of a condition that did not change, and reports whether any did.
func mergeConditions(have, want []metav1.Condition) ([]metav1.Condition, bool) {
	now := metav1.Now()
	changed := len(have) != len(want)
	merged := make([]metav1.Condition, len(want))
	for index := range want {
		condition := want[index]
		previous := findCondition(have, condition.Type)
		if previous != nil && previous.Status == condition.Status &&
			previous.Reason == condition.Reason && previous.Message == condition.Message {
			condition.LastTransitionTime = previous.LastTransitionTime
		} else {
			condition.LastTransitionTime = now
			changed = true
		}
		merged[index] = condition
	}
	return merged, changed
}

func findCondition(conditions []metav1.Condition, kind string) *metav1.Condition {
	at := slices.IndexFunc(conditions, func(condition metav1.Condition) bool { return condition.Type == kind })
	if at < 0 {
		return nil
	}
	return &conditions[at]
}

// conditionsOf says what the set as a whole is doing, from the replica entries.
func conditionsOf(set *irov1alpha1.EngineGroupSet) []metav1.Condition {
	accepted := metav1.Condition{
		Type: irov1alpha1.ConditionAccepted, Status: metav1.ConditionTrue,
		Reason: "Valid", Message: "spec accepted", ObservedGeneration: set.Generation,
	}
	ready := metav1.Condition{
		Type: irov1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: "Serving", ObservedGeneration: set.Generation,
	}
	progressing := metav1.Condition{
		Type: irov1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
		Reason: "Idle", ObservedGeneration: set.Generation,
	}
	degraded := metav1.Condition{
		Type: irov1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
		Reason: "Full", ObservedGeneration: set.Generation,
	}

	serving := 0
	belowFull := ""
	for index := range set.Status.Groups {
		group := &set.Status.Groups[index]
		if group.Phase != irov1alpha1.PhaseServing {
			continue
		}
		serving++
		if reason := belowFullReason(group); reason != "" && belowFull == "" {
			belowFull = fmt.Sprintf("replica %d: %s", group.Index, reason)
		}
	}
	switch {
	case len(set.Status.Groups) == 0:
		ready.Status, ready.Reason = metav1.ConditionFalse, "Empty"
		degraded.Reason = "Empty"
	case serving == len(set.Status.Groups) && belowFull != "":
		degraded.Status, degraded.Reason, degraded.Message = metav1.ConditionTrue, "BelowFull", belowFull
	case serving == len(set.Status.Groups):
	default:
		ready.Status, ready.Reason = metav1.ConditionFalse, "Recovering"
		progressing.Status, progressing.Reason = metav1.ConditionTrue, "Recovering"
		degraded.Status, degraded.Reason = metav1.ConditionTrue, "BelowFull"
	}
	return []metav1.Condition{accepted, ready, progressing, degraded}
}

// belowFullReason says why a serving replica is below full: a member that is not admitted, or a Pod with no
// member of its own. It returns an empty string when every Pod holds admitted members only.
func belowFullReason(group *irov1alpha1.GroupStatus) string {
	for index := range group.Members {
		member := &group.Members[index]
		if member.State != irov1alpha1.MemberAdmitted {
			return fmt.Sprintf("%s is %s", member.ID, member.State)
		}
	}
	for index := range group.Pods {
		pod := &group.Pods[index]
		if !slices.ContainsFunc(group.Members, func(member irov1alpha1.MemberStatus) bool {
			return identityIn(member.ID) == pod.Identity
		}) {
			return fmt.Sprintf("pod %s has no member", pod.Name)
		}
	}
	return ""
}

// identityIn reads the Pod identity out of a member ID, which is <name>@<identity>.
func identityIn(id string) string {
	if at := strings.LastIndex(id, "@"); at >= 0 {
		return id[at+1:]
	}
	return ""
}
