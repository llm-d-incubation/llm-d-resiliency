// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//nolint:testpackage // The policy reader is unexported in effect and the tests drive it directly.
package enginefault

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func policiesFor(t *testing.T, data map[string]string) *Policies {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "iro-ft-policies", Namespace: "llm-d"},
		Data:       data,
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(object).Build()
	return &Policies{Reader: reader, Name: "iro-ft-policies"}
}

func TestPoliciesOfTheNamedKey(t *testing.T) {
	policies := policiesFor(t, map[string]string{
		"default": "diagnosisTimeout: 75s\napplyTimeout: 90s",
		"decode":  "diagnosisTimeout: 45s\nmaxAttempts: \"5\"",
	})
	config, fallbacks, err := policies.Load(t.Context(), "llm-d", "decode")
	if err != nil {
		t.Fatal(err)
	}
	if len(fallbacks) != 0 {
		t.Fatalf("fallbacks = %v, want none", fallbacks)
	}
	if config.DiagnosisTimeout != 45*time.Second {
		t.Errorf("diagnosisTimeout = %s, want the key's own value", config.DiagnosisTimeout)
	}
	if config.ApplyTimeout != 90*time.Second {
		t.Errorf("applyTimeout = %s, want the default key's value", config.ApplyTimeout)
	}
	if config.MaxAttempts != 5 {
		t.Errorf("maxAttempts = %d, want the key's value", config.MaxAttempts)
	}
}

func TestPoliciesOfASetWithoutAKey(t *testing.T) {
	policies := policiesFor(t, map[string]string{"default": "confirmWindow: 5s"})
	config, _, err := policies.Load(t.Context(), "llm-d", "")
	if err != nil {
		t.Fatal(err)
	}
	if config.ConfirmWindow != 5*time.Second {
		t.Errorf("confirmWindow = %s, want the default key's value", config.ConfirmWindow)
	}
	if config.DiagnosisTimeout != Defaults().DiagnosisTimeout {
		t.Errorf("diagnosisTimeout = %s, want the built-in default", config.DiagnosisTimeout)
	}
}

func TestPoliciesFallBackPerValue(t *testing.T) {
	policies := policiesFor(t, map[string]string{
		"default": "diagnosisTimeout: 30s\ncapacityRestore: release",
		"broken":  "diagnosisTimeout: soon\ncapacityRestore: teleport",
	})
	config, fallbacks, err := policies.Load(t.Context(), "llm-d", "broken")
	if err != nil {
		t.Fatal(err)
	}
	if config.DiagnosisTimeout != 30*time.Second {
		t.Errorf("diagnosisTimeout = %s, want the default key's value", config.DiagnosisTimeout)
	}
	if config.CapacityRestore != RestoreRelease {
		t.Errorf("capacityRestore = %s, want the default key's value", config.CapacityRestore)
	}
	if len(fallbacks) != 2 {
		t.Errorf("fallbacks = %v, want the two values that fell back", fallbacks)
	}
}

func TestPoliciesWithoutTheConfigMap(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	policies := &Policies{Reader: fake.NewClientBuilder().WithScheme(scheme).Build(), Name: "iro-ft-policies"}
	config, fallbacks, err := policies.Load(t.Context(), "llm-d", "decode")
	if err != nil {
		t.Fatal(err)
	}
	if len(fallbacks) != 0 {
		t.Error("a missing ConfigMap reported a fallback")
	}
	if config != Defaults() {
		t.Errorf("config = %+v, want every built-in default", config)
	}
}
