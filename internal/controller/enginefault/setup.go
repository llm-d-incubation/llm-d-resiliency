// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault

import (
	"context"
	"errors"
	"flag"
	"maps"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	crbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	irov1alpha1 "github.com/llm-d/llm-d-resiliency-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"

	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

type EngineFactory interface {
	BindFlags(flags *flag.FlagSet)
	New() (engine.Engine, error)
}

type WorkloadFactory interface {
	BindFlags(flags *flag.FlagSet)
	// Sources are the object kinds whose changes can matter to a set.
	Sources() []workload.Source
	New(reader client.Reader, writer client.Client, group workload.GroupOptions) (workload.Workload, error)
}

type Options struct {
	Enabled   bool
	DryRun    bool
	Policies  string
	Engines   map[string]EngineFactory
	Workloads map[string]WorkloadFactory
}

func Defaults() Config {
	return Config{
		PollInterval: time.Second, DiagnosisTimeout: 75 * time.Second, ApplyTimeout: 90 * time.Second,
		VerifyTimeout: 2 * time.Minute, UnseenTimeout: 10 * time.Minute, FlapWindow: 2 * time.Minute,
		ConfirmWindow: 2 * time.Second, MaxAttempts: 3,
		CapacityRestore: RestoreResetPod, ReconcileAfter: 10 * time.Second,
	}
}

func (options *Options) BindFlags(flags *flag.FlagSet) {
	flags.BoolVar(&options.Enabled, "enable-engine-ft", false, "recover inference engine faults (needs --leader-elect)")
	flags.BoolVar(&options.DryRun, "ft-dry-run", false, "decide as usual, but only log what recovery would do")
	flags.StringVar(&options.Policies, "ft-policies", "iro-ft-policies",
		"ConfigMap whose keys are the recovery policies")
	for _, name := range slices.Sorted(maps.Keys(options.Engines)) {
		options.Engines[name].BindFlags(flags)
	}
	for _, name := range slices.Sorted(maps.Keys(options.Workloads)) {
		options.Workloads[name].BindFlags(flags)
	}
}

func (options *Options) Setup(mgr ctrl.Manager, recorder Recorder) error {
	if !options.Enabled {
		return nil
	}
	if options.Policies == "" {
		return errors.New("--ft-policies needs a ConfigMap name")
	}
	reconciler := &Reconciler{
		Reader:    mgr.GetAPIReader(),
		Writer:    mgr.GetClient(),
		Engines:   options.Engines,
		Workloads: options.Workloads,
		Policies:  Policies{Reader: mgr.GetAPIReader(), Name: options.Policies},
		Recorder:  recorder,
		DryRun:    options.DryRun,
	}
	// The observer's events are internal: they arrive on a channel, so no Kubernetes object carries them.
	changed := make(chan event.GenericEvent, 64)
	builder := ctrl.NewControllerManagedBy(mgr).
		For(&irov1alpha1.EngineGroupSet{}, crbuilder.WithPredicates(setChanged())).
		WithOptions(ctrlcache.Options{MaxConcurrentReconciles: 2}).
		WatchesRawSource(source.Channel(changed, &handler.EnqueueRequestForObject{})).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(reconciler.policyChanged),
			crbuilder.WithPredicates(policyEdited(options.Policies)))
	for _, name := range slices.Sorted(maps.Keys(options.Workloads)) {
		for _, kind := range options.Workloads[name].Sources() {
			var watch []crbuilder.WatchesOption
			if kind.Predicate != nil {
				watch = []crbuilder.WatchesOption{crbuilder.WithPredicates(kind.Predicate)}
			}
			builder = builder.Watches(kind.Object, handler.EnqueueRequestsFromMapFunc(reconciler.setsFor), watch...)
		}
	}
	build, err := builder.Build(reconciler)
	if err != nil {
		return err
	}
	return mgr.Add(observerRunner{
		mgr: mgr, build: build, changed: changed, reconciler: reconciler,
		options: options, engines: options.Engines,
	})
}

// setChanged passes create and delete events, and updates that change the spec. A status write leaves the
// generation alone, so it does not enqueue: the reconcile must not trigger itself.
func setChanged() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(update event.UpdateEvent) bool {
			return update.ObjectOld.GetGeneration() != update.ObjectNew.GetGeneration()
		},
	}
}

// observerRunner runs one observer per registered engine plugin, and stops with the manager.
type observerRunner struct {
	mgr        ctrl.Manager
	build      ctrlcache.Controller
	changed    chan event.GenericEvent
	reconciler *Reconciler
	options    *Options
	engines    map[string]EngineFactory
}

func (*observerRunner) NeedLeaderElection() bool { return true }

func (runner observerRunner) Start(ctx context.Context) error {
	defer close(runner.changed)
	eng, err := runner.engine()
	if err != nil {
		return err
	}
	observer := &Observer{
		Driver: eng,
		Sets: func() []SetPods {
			sets, err := runner.sets(ctx)
			if err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "list the sets to observe")
				return nil
			}
			return sets
		},
		Report: func(set types.NamespacedName, observation engine.Observation) {
			runner.reconciler.Report(set, observation, time.Now())
		},
		Changed: func(set types.NamespacedName) {
			select {
			case runner.changed <- event.GenericEvent{Object: &irov1alpha1.EngineGroupSet{
				ObjectMeta: metav1.ObjectMeta{Namespace: set.Namespace, Name: set.Name},
			}}:
			default:
				// The queue is full, so a reconcile is already on its way for some set.
			}
		},
		Interval: Defaults().PollInterval,
	}
	return observer.Run(ctx)
}

// engine builds the plugin of the first registered engine, which is the one every set names today.
func (runner observerRunner) engine() (engine.Engine, error) {
	for _, name := range slices.Sorted(maps.Keys(runner.engines)) {
		return runner.engines[name].New()
	}
	return nil, errors.New("no engine plugin to observe with")
}

// sets lists every set in the namespace with the Pods its selector currently matches.
func (runner observerRunner) sets(ctx context.Context) ([]SetPods, error) {
	list := &irov1alpha1.EngineGroupSetList{}
	if err := runner.mgr.GetClient().List(ctx, list); err != nil {
		return nil, err
	}
	sets := make([]SetPods, 0, len(list.Items))
	for index := range list.Items {
		set := &list.Items[index]
		selector, err := metav1.LabelSelectorAsSelector(&set.Spec.Selector)
		if err != nil {
			continue
		}
		workloadFactory, ok := runner.options.Workloads[set.Spec.Workload]
		if !ok {
			continue
		}
		wl, err := workloadFactory.New(runner.mgr.GetAPIReader(), runner.mgr.GetClient(),
			workload.GroupOptions{Namespace: set.Namespace, Selector: selector})
		if err != nil {
			continue
		}
		discovery, err := wl.Discover(ctx)
		if err != nil {
			continue
		}
		setPods := SetPods{Set: client.ObjectKeyFromObject(set)}
		for group := range discovery.Groups {
			setPods.Pods = append(setPods.Pods, discovery.Groups[group].Pods...)
		}
		sets = append(sets, setPods)
	}
	return sets, nil
}
