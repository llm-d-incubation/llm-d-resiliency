// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

// Package lws is the LeaderWorkerSet workload. See docs/components/workloads/lws.md.
package lws

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

const (
	labelPrefix           = "leaderworkerset.sigs.k8s.io/"
	recreatePending       = labelPrefix + "group-recreate-pending"
	budgetExhausted       = labelPrefix + "group-restart-budget-exhausted"
	activePortsAnnotation = "llm-d.ai/active-ports"
)

// Options are the manager-wide settings of the plugin. Which target it serves comes from the set's selector.
type Options struct {
	EngineContainers []string
}

func (options *Options) BindFlags(flags *flag.FlagSet) {
	flags.Func("lws-engine-containers",
		"comma-separated containers that run the engine; their restarts change a Pod's identity "+
			"(default: every container in spec.containers)",
		func(value string) error {
			options.EngineContainers = nil
			for name := range strings.SplitSeq(value, ",") {
				if name = strings.TrimSpace(name); name != "" {
					options.EngineContainers = append(options.EngineContainers, name)
				}
			}
			return nil
		})
}

// Sources are the objects whose changes can matter: the target itself, and its Pods.
func (*Options) Sources() []workload.Source {
	pods := labels.NewSelector()
	requirement, err := labels.NewRequirement(labelPrefix+"name", selection.Exists, nil)
	if err == nil {
		pods = pods.Add(*requirement)
	}
	return []workload.Source{
		{Object: &unstructured.Unstructured{
			Object: map[string]any{"apiVersion": "leaderworkerset.x-k8s.io/v1", "kind": "LeaderWorkerSet"},
		}},
		{Object: &corev1.Pod{}, Predicate: podChanged(pods)},
	}
}

// podChanged passes a Pod whose deletion, phase, readiness, restart count or labels changed.
func podChanged(pods labels.Selector) predicate.Predicate {
	relevant := func(object client.Object) bool {
		return pods.Matches(labels.Set(object.GetLabels()))
	}
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(update event.UpdateEvent) bool {
			if !relevant(update.ObjectNew) {
				return false
			}
			old, ok := update.ObjectOld.(*corev1.Pod)
			if !ok {
				return true
			}
			next, ok := update.ObjectNew.(*corev1.Pod)
			if !ok {
				return true
			}
			return old.Status.Phase != next.Status.Phase ||
				readyOf(old) != readyOf(next) ||
				restartsOf(old) != restartsOf(next) ||
				!maps.Equal(old.Labels, next.Labels)
		},
		DeleteFunc: func(removal event.DeleteEvent) bool { return relevant(removal.Object) },
	}
}

func readyOf(pod *corev1.Pod) bool {
	for index := range pod.Status.Conditions {
		if pod.Status.Conditions[index].Type == corev1.PodReady {
			return pod.Status.Conditions[index].Status == corev1.ConditionTrue
		}
	}
	return false
}

func restartsOf(pod *corev1.Pod) int32 {
	restarts := int32(0)
	for index := range pod.Status.ContainerStatuses {
		restarts += pod.Status.ContainerStatuses[index].RestartCount
	}
	return restarts
}

func (options *Options) New(
	reader client.Reader, writer client.Client, group workload.GroupOptions,
) (workload.Workload, error) {
	if reader == nil || writer == nil || group.Namespace == "" || group.Selector == nil {
		return nil, errors.New("the LWS workload needs a namespace and a selector")
	}
	return &Workload{
		reader:    reader,
		writer:    writer,
		namespace: group.Namespace,
		selector:  group.Selector,
		engines:   slices.Clone(options.EngineContainers),
	}, nil
}

type Workload struct {
	reader    client.Reader
	writer    client.Client
	namespace string
	selector  labels.Selector
	engines   []string
	// target is the object the last Discover matched. The calls that name a Pod read it, and the reconcile loop
	// reaches them only after a Discover of the same set.
	target workload.Target
}

func (lws *Workload) Discover(ctx context.Context) (workload.Discovery, error) {
	set, err := lws.resolve(ctx)
	if err != nil {
		return workload.Discovery{}, err
	}
	name := set.GetName()
	lws.target = workload.Target{Name: name, UID: string(set.GetUID())}
	replicas, recreates, err := spec(set)
	if err != nil {
		return workload.Discovery{}, err
	}
	var list corev1.PodList
	if err := lws.reader.List(ctx, &list, client.InNamespace(lws.namespace), client.MatchingLabels{
		labelPrefix + "name": name,
	}); err != nil {
		return workload.Discovery{}, err
	}
	groups := make([]workload.Group, replicas)
	for index := range groups {
		groups[index].Index = int32(index) //nolint:gosec // The index comes from the slice length.
	}
	pods := map[int32][]corev1.Pod{}
	leaders := map[int32]*corev1.Pod{}
	for index := range list.Items {
		pod := &list.Items[index]
		number, worker, err := lws.parse(name, pod)
		if err != nil {
			return workload.Discovery{}, err
		}
		if worker == 0 {
			leaders[number] = pod
		}
		pods[number] = append(pods[number], *pod)
	}
	for number, groupPods := range pods {
		if int(number) >= len(groups) {
			// The replica is going away, and the workload removes its Pods.
			continue
		}
		group := &groups[number]
		for index := range groupPods {
			pod := &groupPods[index]
			id, err := identity(pod, lws.engines)
			if err != nil {
				return workload.Discovery{}, err
			}
			worker, err := strconv.Atoi(pod.Labels[labelPrefix+"worker-index"])
			if err != nil {
				return workload.Discovery{}, fmt.Errorf("invalid worker index for Pod %s", pod.Name)
			}
			active, activeSet := activePortsOf(pod)
			group.Pods = append(group.Pods, workload.Pod{
				Name: pod.Name, UID: string(pod.UID), IP: pod.Status.PodIP, Index: worker,
				Identity: id, Node: pod.Spec.NodeName, State: state(pod),
				ActivePorts: active, ActivePortsSet: activeSet,
			})
		}
		slices.SortFunc(group.Pods, func(left, right workload.Pod) int { return cmp.Compare(left.Index, right.Index) })
		group.RecreateStopped = annotated(leaders[number], budgetExhausted)
		group.Recreating = !group.RecreateStopped && recreating(leaders[number], groupPods, recreates)
	}
	return workload.Discovery{Target: lws.target, Groups: groups}, nil
}

// resolve finds the one object the selector matches.
func (lws *Workload) resolve(ctx context.Context) (*unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "leaderworkerset.x-k8s.io", Version: "v1", Kind: "LeaderWorkerSetList",
	})
	if err := lws.reader.List(ctx, list, client.InNamespace(lws.namespace),
		client.MatchingLabelsSelector{Selector: lws.selector}); err != nil {
		return nil, err
	}
	switch len(list.Items) {
	case 0:
		return nil, workload.ErrNoTarget
	case 1:
		return &list.Items[0], nil
	}
	return nil, workload.ErrAmbiguousTarget
}

// parse reads a Pod's place in the target, and refuses a Pod whose name does not match it.
//
//nolint:gocritic // Naming the results would not say more than the paragraph above.
func (lws *Workload) parse(target string, pod *corev1.Pod) (int32, int, error) {
	number, err := strconv.Atoi(pod.Labels[labelPrefix+"group-index"])
	if err != nil || number < 0 {
		return 0, 0, fmt.Errorf("invalid group index for Pod %s", pod.Name)
	}
	worker, parseErr := strconv.Atoi(pod.Labels[labelPrefix+"worker-index"])
	if parseErr != nil || worker < 0 || pod.Name != podName(target, int32(number), worker) { //nolint:gosec // Checked above.
		return 0, 0, fmt.Errorf("invalid worker identity for Pod %s", pod.Name)
	}
	return int32(number), worker, nil //nolint:gosec // Checked above.
}

func (lws *Workload) Reset(ctx context.Context, pods []workload.PodRef) error {
	for _, pod := range pods {
		if lws.isLeader(pod) {
			// The LWS recreates the whole replica when its leader goes, so ResetAll owns that Pod.
			return workload.ErrUnsupported
		}
		if pod.UID == "" {
			return fmt.Errorf("pod %s has no UID", pod.Name)
		}
	}
	set, err := lws.resolve(ctx)
	if err != nil {
		return err
	}
	_, recreates, err := spec(set)
	if err != nil {
		return err
	}
	if recreates {
		return workload.ErrUnsupported
	}
	var errs []error
	for _, pod := range pods {
		errs = append(errs, lws.delete(ctx, pod))
	}
	return errors.Join(errs...)
}

// ResetAll deletes the leader of the group its Pods belong to, which makes the LWS recreate that group.
func (lws *Workload) ResetAll(ctx context.Context, pods []workload.PodRef) error {
	index := slices.IndexFunc(pods, lws.isLeader)
	if index < 0 {
		return errors.New("ResetAll needs the leader Pod")
	}
	return lws.delete(ctx, pods[index], client.PropagationPolicy(metav1.DeletePropagationForeground))
}

// isLeader reports whether the Pod is the leader of its group: <lws>-<group>.
func (lws *Workload) isLeader(pod workload.PodRef) bool {
	number, err := strconv.Atoi(strings.TrimPrefix(pod.Name, lws.target.Name+"-"))
	return err == nil && pod.Name == podName(lws.target.Name, int32(number), 0) //nolint:gosec // Few digits.
}

func (*Workload) Release(context.Context, []workload.PodRef) error {
	return workload.ErrUnsupported
}

// activePortsOf reads a Pod's routing annotation. An empty value is a closed Pod; an absent or invalid
// value is reported as not set so the controller writes one.
func activePortsOf(pod *corev1.Pod) ([]int, bool) {
	value, ok := pod.Annotations[activePortsAnnotation]
	if !ok {
		return nil, false
	}
	if value == "" {
		return []int{}, true
	}
	values := strings.Split(value, ",")
	ports := make([]int, 0, len(values))
	for _, item := range values {
		port, err := strconv.Atoi(strings.TrimSpace(item))
		if err != nil || port < 1 || port > 65535 {
			return nil, false
		}
		ports = append(ports, port)
	}
	slices.Sort(ports)
	return slices.Compact(ports), true
}

// SetActivePorts writes the router's view of the Pod's serving ports. It is idempotent: a Pod that already
// has the value is not patched, and a Pod that is gone or replaced is left alone.
func (lws *Workload) SetActivePorts(ctx context.Context, ref workload.PodRef, ports []int) error {
	if ref.UID == "" {
		return fmt.Errorf("pod %s has no UID", ref.Name)
	}
	ordered := slices.Clone(ports)
	slices.Sort(ordered)
	ordered = slices.Compact(ordered)
	for _, port := range ordered {
		if port < 1 || port > 65535 {
			return fmt.Errorf("pod %s has invalid port %d", ref.Name, port)
		}
	}
	values := make([]string, len(ordered))
	for index, port := range ordered {
		values[index] = strconv.Itoa(port)
	}
	value := strings.Join(values, ",")

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: lws.namespace, Name: ref.Name}}
	if err := lws.reader.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if string(pod.UID) != ref.UID {
		return nil
	}
	if current, ok := pod.Annotations[activePortsAnnotation]; ok && current == value {
		return nil
	}
	base := pod.DeepCopy()
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[activePortsAnnotation] = value
	err := lws.writer.Patch(ctx, pod, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

func (lws *Workload) delete(ctx context.Context, ref workload.PodRef, options ...client.DeleteOption) error {
	if ref.UID == "" {
		return fmt.Errorf("pod %s has no UID", ref.Name)
	}
	uid := types.UID(ref.UID)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: lws.namespace, Name: ref.Name}}
	err := lws.writer.Delete(ctx, pod, append(options, client.Preconditions{UID: &uid})...)
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

func podName(target string, group int32, worker int) string {
	leader := target + "-" + strconv.Itoa(int(group))
	if worker == 0 {
		return leader
	}
	return leader + "-" + strconv.Itoa(worker)
}

// spec reports how many replicas the LWS holds, and whether it recreates a group when one of its Pods fails.
//
//nolint:gocritic // Naming the results would not say more than the sentence above.
func spec(set *unstructured.Unstructured) (int32, bool, error) {
	var value struct {
		Spec struct {
			Replicas             *int64 `json:"replicas"`
			GroupIdentity        string `json:"groupIdentity"`
			LeaderWorkerTemplate struct {
				Size          *int64 `json:"size"`
				RestartPolicy string `json:"restartPolicy"`
			} `json:"leaderWorkerTemplate"`
		} `json:"spec"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(set.Object, &value); err != nil {
		return 0, false, err
	}
	template := value.Spec.LeaderWorkerTemplate
	switch {
	case !set.GetDeletionTimestamp().IsZero():
		return 0, false, errors.New("LWS is being deleted")
	case value.Spec.Replicas == nil || *value.Spec.Replicas < 0:
		return 0, false, errors.New("LWS needs a replica count")
	case template.Size == nil || *template.Size < 1:
		return 0, false, errors.New("LWS group size must be positive")
	case value.Spec.GroupIdentity != "" && value.Spec.GroupIdentity != "Ordinal":
		return 0, false, errors.New("LWS groupIdentity must be Ordinal")
	}
	replicas := int32(*value.Spec.Replicas) //nolint:gosec // Refuses more replicas than a set can hold.
	if int64(replicas) != *value.Spec.Replicas {
		return 0, false, errors.New("LWS has too many replicas")
	}
	switch template.RestartPolicy {
	case "", "RecreateGroupOnPodRestart":
		return replicas, true, nil
	case "None":
		return replicas, false, nil
	}
	return 0, false, fmt.Errorf("unsupported LWS restartPolicy %q", template.RestartPolicy)
}

func recreating(leader *corev1.Pod, pods []corev1.Pod, recreates bool) bool {
	if leader == nil || leader.DeletionTimestamp != nil || annotated(leader, recreatePending) {
		return true
	}
	for index := range pods {
		pod := &pods[index]
		if pod.CreationTimestamp.Before(&leader.CreationTimestamp) {
			return true
		}
		if recreates && (pod.DeletionTimestamp != nil || restarted(pod)) {
			return true
		}
	}
	return false
}

func annotated(pod *corev1.Pod, key string) bool {
	if pod == nil {
		return false
	}
	_, ok := pod.Annotations[key]
	return ok
}

func identity(pod *corev1.Pod, engines []string) (string, error) {
	hash := sha256.New()
	hash.Write([]byte(pod.UID))
	if len(engines) > 0 && !slices.ContainsFunc(slices.Concat(pod.Spec.Containers, pod.Spec.InitContainers),
		func(container corev1.Container) bool { return slices.Contains(engines, container.Name) }) {
		return "", fmt.Errorf("pod %s has none of the engine containers %v", pod.Name, engines)
	}
	add := func(specs []corev1.Container, list []corev1.ContainerStatus) {
		for index := range specs {
			name := specs[index].Name
			if len(engines) > 0 && !slices.Contains(engines, name) {
				continue
			}
			if status, ok := find(list, name); ok {
				fmt.Fprintf(hash, "/%s/%s/%d", status.Name, status.ContainerID, status.RestartCount)
			}
		}
	}
	add(pod.Spec.Containers, pod.Status.ContainerStatuses)
	if len(engines) > 0 {
		add(pod.Spec.InitContainers, pod.Status.InitContainerStatuses)
	}
	return hex.EncodeToString(hash.Sum(nil))[:16], nil
}

func state(pod *corev1.Pod) workload.PodState {
	switch {
	case pod.DeletionTimestamp != nil:
		return workload.PodTerminating
	case running(pod) && net.ParseIP(pod.Status.PodIP) != nil:
		return workload.PodReady
	}
	return workload.PodStarting
}

func running(pod *corev1.Pod) bool {
	if len(pod.Spec.Containers) == 0 {
		return false
	}
	for index := range pod.Spec.InitContainers {
		status, ok := find(pod.Status.InitContainerStatuses, pod.Spec.InitContainers[index].Name)
		done := ok && status.State.Terminated != nil && status.State.Terminated.ExitCode == 0
		if !ok || status.ContainerID == "" || (status.State.Running == nil && !done) {
			return false
		}
	}
	for index := range pod.Spec.Containers {
		status, ok := find(pod.Status.ContainerStatuses, pod.Spec.Containers[index].Name)
		if !ok || status.ContainerID == "" || status.State.Running == nil {
			return false
		}
	}
	return true
}

func restarted(pod *corev1.Pod) bool {
	list := statuses(pod)
	for index := range list {
		if list[index].RestartCount > 0 {
			return true
		}
	}
	for index := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[index].State.Terminated != nil {
			return true
		}
	}
	return false
}

func statuses(pod *corev1.Pod) []corev1.ContainerStatus {
	var result []corev1.ContainerStatus
	for index := range pod.Spec.InitContainers {
		if status, ok := find(pod.Status.InitContainerStatuses, pod.Spec.InitContainers[index].Name); ok {
			result = append(result, status)
		}
	}
	for index := range pod.Spec.Containers {
		if status, ok := find(pod.Status.ContainerStatuses, pod.Spec.Containers[index].Name); ok {
			result = append(result, status)
		}
	}
	return result
}

func find(list []corev1.ContainerStatus, name string) (corev1.ContainerStatus, bool) {
	index := slices.IndexFunc(list, func(status corev1.ContainerStatus) bool { return status.Name == name })
	if index < 0 {
		return corev1.ContainerStatus{}, false
	}
	return list[index], true
}
