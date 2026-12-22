// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

var placeholder = regexp.MustCompile(`\$\{([A-Z_][A-Z0-9_]*)\}`)

var allowedVariables = []string{
	"NAMESPACE", "VLLM_IMAGE", "IRO_IMAGE", "LWS_NAME", "RANKS", "API_PORT",
	"RPC_PORT", "MODEL", "IMAGE_PULL_SECRET", "MODEL_CACHE_PVC", "SRIOV_NETWORK",
	"GPU_RESOURCE", "RDMA_RESOURCE", "SRIOV_RESOURCE",
}

// Env is one deployed e2e group and the cluster access used to assert on it.
type Env struct {
	Config           *Config
	Kube             *Kube
	CreatedNamespace bool
}

// Setup creates the namespace when needed, renders the base fixtures and
// applies them. The caller waits for the group to serve before injecting a
// fault. Cleanup is registered before the first apply so a partial setup still
// leaves the cluster in a known state.
func Setup(ctx context.Context, t *testing.T, config *Config) *Env {
	t.Helper()
	if err := config.Validate(); err != nil {
		t.Fatalf("e2e config: %v", err)
	}
	kube, err := NewKube(config)
	if err != nil {
		t.Fatalf("e2e kube client: %v", err)
	}
	created, err := kube.EnsureNamespace(ctx, config.Namespace)
	if err != nil {
		t.Fatalf("e2e namespace: %v", err)
	}
	env := &Env{Config: config, Kube: kube, CreatedNamespace: created}
	t.Cleanup(func() { env.Cleanup(context.WithoutCancel(ctx), t) })
	if !config.ApplyFixtures {
		return env
	}
	if err := env.applyFixtures(ctx); err != nil {
		t.Fatalf("e2e fixtures: %v", err)
	}
	if err := kube.RolloutStatus(ctx, config.IRONamespace, config.IRODeployment, 5*time.Minute); err != nil {
		t.Fatalf("e2e IRO rollout: %v", err)
	}
	return env
}

// applyFixtures renders and applies the LWS and IRO manifests.
func (env *Env) applyFixtures(ctx context.Context) error {
	values := env.templateValues()
	for _, name := range []string{"lws.yaml", "iro.yaml"} {
		raw, err := readArtifact(name)
		if err != nil {
			return err
		}
		rendered := Render(raw, values, allowedVariables)
		if output, err := env.Kube.Apply(ctx, []byte(rendered)); err != nil {
			return fmt.Errorf("apply %s: %w: %s", name, err, output)
		}
	}
	return nil
}

func (env *Env) templateValues() map[string]string {
	config := env.Config
	return map[string]string{
		"NAMESPACE":         config.Namespace,
		"VLLM_IMAGE":        config.VLLMImage,
		"IRO_IMAGE":         config.IROImage,
		"LWS_NAME":          config.LWSName,
		"RANKS":             strconv.Itoa(config.Ranks),
		"API_PORT":          strconv.Itoa(config.APIPort),
		"RPC_PORT":          strconv.Itoa(config.RPCPort),
		"MODEL":             config.Model,
		"IMAGE_PULL_SECRET": config.PullSecret,
		"MODEL_CACHE_PVC":   config.ModelCachePVC,
		"SRIOV_NETWORK":     config.SRIOVNetwork,
		"GPU_RESOURCE":      config.GPUResource,
		"RDMA_RESOURCE":     config.RDMAResource,
		"SRIOV_RESOURCE":    config.SRIOVResource,
	}
}

// Cleanup dumps the journal and IRO logs on failure, then removes the
// namespace if this run created it. E2E_KEEP_CLUSTER_ON_FAILURE keeps the
// namespace on failure; E2E_KEEP_NAMESPACE always keeps it.
func (env *Env) Cleanup(ctx context.Context, t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if t.Failed() {
		env.logFailure(ctx, t)
		if env.Config.KeepOnFailure {
			t.Logf("keeping namespace %s after failure", env.Config.Namespace)
			return
		}
	}
	if env.CreatedNamespace && env.Config.DeleteNS {
		if err := env.Kube.DeleteNamespace(ctx, env.Config.Namespace); err != nil {
			t.Logf("delete namespace %s: %v", env.Config.Namespace, err)
		}
	}
}

func (env *Env) logFailure(ctx context.Context, t *testing.T) {
	t.Helper()
	if journal, err := env.Kube.ReadJournal(ctx, env.Config.Namespace, env.Config.StateCM); err == nil {
		t.Logf("journal at failure: phase=%s reason=%q members=%v", journal.Phase, journal.Reason, journal.Tally())
	} else {
		t.Logf("journal at failure: %v", err)
	}
	if logs, err := env.Kube.Logs(ctx, env.Config.IRONamespace, env.Config.IRODeployment); err == nil {
		t.Logf("IRO logs at failure:\n%s", logs)
	} else {
		t.Logf("IRO logs at failure: %v", err)
	}
}

// Journal reads the current journal.
func (env *Env) Journal(t *testing.T) Journal {
	t.Helper()
	journal, err := env.Kube.ReadJournal(context.Background(), env.Config.Namespace, env.Config.StateCM)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	return journal
}

// WaitJournal polls the journal until predicate holds, or fails with the last
// phase, reason and member tally.
func (env *Env) WaitJournal(t *testing.T, timeout time.Duration, predicate func(Journal) bool) Journal {
	t.Helper()
	var last Journal
	err := Eventually(context.Background(), timeout, 2*time.Second, func(ctx context.Context) error {
		journal, err := env.Kube.ReadJournal(ctx, env.Config.Namespace, env.Config.StateCM)
		if err != nil {
			return err
		}
		last = journal
		if predicate(journal) {
			return nil
		}
		return fmt.Errorf("phase=%s reason=%q members=%v", journal.Phase, journal.Reason, journal.Tally())
	})
	if err != nil {
		t.Fatalf("wait journal: %v (last phase=%s reason=%q members=%v)", err, last.Phase, last.Reason, last.Tally())
	}
	return last
}

// WaitServing waits for the group to have the expected admitted members.
func (env *Env) WaitServing(t *testing.T, ranks int) Journal {
	t.Helper()
	return env.WaitJournal(t, env.Config.Startup, func(journal Journal) bool {
		return journal.Phase == "serving" && len(journal.Admitted()) == ranks
	})
}

// IROLogs returns the recent IRO Deployment log.
func (env *Env) IROLogs(t *testing.T) string {
	t.Helper()
	logs, err := env.Kube.Logs(context.Background(), env.Config.IRONamespace, env.Config.IRODeployment)
	if err != nil {
		t.Fatalf("read IRO logs: %v", err)
	}
	return logs
}

// PodState reads the engine Pod state.
func (env *Env) PodState(t *testing.T) PodState {
	t.Helper()
	state, err := env.Kube.PodState(context.Background(), env.Config.Namespace, env.Config.Pod, env.Config.Container)
	if err != nil {
		t.Fatalf("read pod state: %v", err)
	}
	return state
}

// Render replaces only allowlisted ${NAME} placeholders. Variables the engine
// command owns, such as ${LWS_LEADER_ADDRESS}, stay for the container shell.
func Render(template string, values map[string]string, allowed []string) string {
	allow := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		allow[name] = struct{}{}
	}
	return placeholder.ReplaceAllStringFunc(template, func(match string) string {
		name := match[2 : len(match)-1]
		if _, ok := allow[name]; !ok {
			return match
		}
		return values[name]
	})
}

func readArtifact(name string) (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("locate harness source")
	}
	path := filepath.Join(filepath.Dir(file), "..", "artifacts", "base", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read fixture %s: %w", name, err)
	}
	return string(raw), nil
}

// CountMarker counts occurrences of a log marker.
func CountMarker(logs, marker string) int {
	return strings.Count(logs, marker)
}

// FirstLineContaining returns the first log line with the marker, or an empty string.
func FirstLineContaining(logs, marker string) string {
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, marker) {
			return line
		}
	}
	return ""
}

// LastLineContaining returns the last log line with the marker, or an empty string.
func LastLineContaining(logs, marker string) string {
	lines := strings.Split(logs, "\n")
	for index := len(lines) - 1; index >= 0; index-- {
		if strings.Contains(lines[index], marker) {
			return lines[index]
		}
	}
	return ""
}
