// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault

import (
	"context"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// DefaultPolicy is the key a set uses when its spec names none.
const DefaultPolicy = "default"

// Policies reads the waits from the policies ConfigMap: one key per policy, each key a document of the waits.
// A value a key leaves out, or writes wrongly, comes from the default key, then from the built-in defaults. See
// docs/design/namespaced-controller.md.
type Policies struct {
	Reader client.Reader
	Name   string
}

// Load reads the policy this set names. The second result names the values that fell back, so the caller can
// report them.
func (policies *Policies) Load(ctx context.Context, namespace, name string) (Config, []string, error) {
	config := Defaults()
	object := &corev1.ConfigMap{}
	err := policies.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: policies.Name}, object)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return config, nil, nil
		}
		return config, nil, err
	}
	base := settings(object.Data[DefaultPolicy])
	own := settings(object.Data[policyKey(name)])
	fallbacks := applyPolicy(&config, own, base)
	return config, fallbacks, nil
}

func policyKey(name string) string {
	if name == "" {
		return DefaultPolicy
	}
	return name
}

// settings reads one key of the ConfigMap. A key that does not parse is treated as absent.
func settings(document string) map[string]string {
	values := map[string]string{}
	if document == "" {
		return values
	}
	if err := yaml.Unmarshal([]byte(document), &values); err != nil {
		return map[string]string{}
	}
	return values
}

// applyPolicy writes the set's own values, the default key's for what the set leaves out, and the built-in
// defaults for what neither can use. The result names the settings that fell back.
func applyPolicy(config *Config, own, base map[string]string) []string {
	fallbacks := []string{}
	for setting, value := range own {
		if value == "" {
			continue
		}
		if applySetting(config, setting, value) {
			continue
		}
		fallbacks = append(fallbacks, setting)
		if fromBase, ok := base[setting]; ok && fromBase != "" {
			applySetting(config, setting, fromBase)
		}
	}
	for setting, value := range base {
		if value == "" {
			continue
		}
		if _, own := own[setting]; own {
			continue
		}
		if !applySetting(config, setting, value) {
			fallbacks = append(fallbacks, setting)
		}
	}
	slices.Sort(fallbacks)
	return slices.Compact(fallbacks)
}

func applySetting(config *Config, setting, value string) bool {
	duration := func(destination *time.Duration, positive bool) bool {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < 0 || positive && parsed == 0 {
			return false
		}
		*destination = parsed
		return true
	}
	switch setting {
	case "pollInterval":
		return duration(&config.PollInterval, true)
	case "confirmWindow":
		return duration(&config.ConfirmWindow, true)
	case "diagnosisTimeout":
		return duration(&config.DiagnosisTimeout, true)
	case "applyTimeout":
		return duration(&config.ApplyTimeout, true)
	case "verifyTimeout":
		return duration(&config.VerifyTimeout, false)
	case "unseenTimeout":
		return duration(&config.UnseenTimeout, false)
	case "flapWindow":
		return duration(&config.FlapWindow, true)
	case "reconcileAfter":
		return duration(&config.ReconcileAfter, true)
	case "capacityRestore":
		restore := CapacityRestore(value)
		switch restore {
		case RestoreResetPod, RestoreResetAll, RestoreRelease:
			config.CapacityRestore = restore
			return true
		}
		return false
	case "maxAttempts":
		attempts, err := strconv.Atoi(value)
		if err != nil || attempts < 1 {
			return false
		}
		config.MaxAttempts = int32(attempts) //nolint:gosec // A count above 2^31 is absurd.
		return true
	}
	return false
}
