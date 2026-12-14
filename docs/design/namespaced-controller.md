# Namespaced multi-group controller

- **Status:** Draft
- **Date:** 2026-12-14

## Summary

The existing deployment runs one manager process per engine group. Each process takes the group's namespace and
name as flags, holds its own leader-election lease, and polls one workload. A second group means a second
Deployment, ServiceAccount, Role and lease.

This design runs one namespaced manager per namespace. The manager reconciles `EngineGroup` objects. Each
object enrolls the workload object with the same name and reports the group's health, the current recovery plan
and the last action. The manager keeps one poll loop per object and one journal per group. Adding a group is a
new object; the manager does not restart.

| Goal | Check |
|---|---|
| Many groups per manager | one Deployment and one lease manage N `EngineGroup` objects |
| One namespaced controller | the manager watches one namespace with a namespaced Role |
| Enrollment is explicit | deleting or adding an object starts or stops one group without touching the others |
| Health is visible | `kubectl get eg` and `kubectl describe eg` show the workload, phase, plan and last action |
| Existing recovery is unchanged | phases, deadlines, checks C1-C8, reconfigs, resets and journal format stay as they are |
| Existing journals are adopted | a group moved from the old deployment continues from its saved record |

Non-goals for this version:

- watching `EngineGroup` objects in several namespaces from one manager
- storing the journal in the `EngineGroup` status
- several engine groups behind one target, such as a prefill group and a decode group

## Terms

| Term | Meaning |
|---|---|
| Manager | the Deployment and its process |
| Managed namespace | the one namespace the manager watches |
| EngineGroup | the namespaced API object that enrolls the workload object with the same name and reports its recovery state |
| Target | the workload object with the same name and namespace as the EngineGroup |
| Group | the engine group itself: the Pods and members the target runs |
| Session | the in-memory per-group controller: engine, workload, journal, config and state machine |
| Journal | the ConfigMap `<name>-ft-state` that holds the controller's `Record` |
| Plan | the engine policy's answer for the current observation |
| Action | one engine or workload call the controller makes |

## Deployment topology

The CRD is a cluster-scoped API definition. Every other object is namespaced. The reference deployment puts the
manager in the namespace it manages. That keeps the ServiceAccount, Role, RoleBinding and leader-election Lease
in one namespace.

| Object | Namespace | Made by |
|---|---|---|
| `CustomResourceDefinition/enginegroups.iro.llm-d.ai` | cluster | a cluster administrator, once per cluster |
| Namespace `llm-d` | | a cluster administrator |
| Deployment, ServiceAccount, Role, RoleBinding | `llm-d` | the installation |
| Lease | `llm-d` | the manager, through controller-runtime |
| `EngineGroup` | `llm-d` | the user or a chart, one per workload name |
| Target workload object | `llm-d` | the user or a chart, with the same name as the EngineGroup |
| Journal and incident ConfigMaps | `llm-d` | the manager |
| Events | `llm-d` | the manager |

A Role grants access inside its own namespace. A manager that watches `llm-d` therefore needs a Role in `llm-d`.
Running the manager there keeps the ServiceAccount, Role, RoleBinding and Lease together. A separate operator
namespace is possible: place the Deployment, ServiceAccount, a Role for the leader-election Lease and that
Role's RoleBinding in `iro-system`; place the Role and RoleBinding for the managed resources in `llm-d`; point
the `llm-d` RoleBinding at the ServiceAccount in `iro-system`. The Lease lives in `iro-system` and the manager
creates it. Set `--namespace=llm-d` and `--leader-election-namespace=iro-system`. The manager still watches one
namespace. The reference manifests use the same-namespace deployment.

One manager serves one namespace. A second namespace needs a second Deployment, with its own ServiceAccount,
Role, RoleBinding and Lease. The CRD is installed once.

## The EngineGroup API

| | |
|---|---|
| Group | `iro.llm-d.ai` |
| Version | `v1alpha1` |
| Kind | `EngineGroup` |
| Plural | `enginegroups` |
| Short name | `eg` |
| Scope | Namespaced |
| Subresources | `status` |

An `EngineGroup` enrolls one workload object. The workload object has the same name and namespace as the
EngineGroup. The status reports what the controller sees and does. The controller never creates an EngineGroup
or the workload object. The user or a chart creates both.

### Spec

The target name is the EngineGroup's `metadata.name`. It is not a spec field.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `spec.workload` | string | yes | registered workload plugin/type |
| `spec.engine` | string | yes | registered engine plugin/type |
| `spec.recovery.pollInterval` | duration | yes | poll interval for this group |
| `spec.recovery.diagnosisTimeout` | duration | yes | longest time in `recovering` without an action |
| `spec.recovery.applyTimeout` | duration | yes | longest time a reconfig may stay in flight |
| `spec.recovery.verifyTimeout` | duration | yes | time a failed check after a reconfig is retried |
| `spec.recovery.unseenTimeout` | duration | yes | time without a readable member before a reset |
| `spec.recovery.flapWindow` | duration | yes | C6 window for a reconfig that changes no membership |
| `spec.recovery.capacityRestore` | string | yes | `reset-pod`, `reset-all` or `release` |

The target is the workload object with the same name and namespace as the EngineGroup. The workload plugin knows
the target kind. The spec has no target name, kind, API version or namespace, and no per-group plugin
parameters. The target namespace is the EngineGroup namespace.

`spec.workload` and `spec.engine` are plugin names. The controller reads only `metadata.name`, `spec.workload`,
`spec.engine` and `spec.recovery`. The engine plugin infers ranks, ports and layout from the Pods. The workload
plugin uses its manager-wide options for workload-specific behavior.

### Status

| Field | Type | Meaning |
|---|---|---|
| `status.observedGeneration` | integer | the EngineGroup generation this status was built from |
| `status.phase` | string | `starting`, `serving` or `recovering` |
| `status.reason` | string | the controller's reason for the phase |
| `status.since` | time | when the phase started |
| `status.conditions` | list | `Accepted`, `Ready`, `Progressing`, `Degraded` |
| `status.group` | object | whether the workload object and its Pods were read, and whether the workload is recreating |
| `status.pods` | list | Pods as the workload reported them, with their member names |
| `status.members` | list | engine members, their Pod, port and state |
| `status.plan` | object | the current policy plan and what the controller did with it |
| `status.lastAction` | object | the last engine or workload action and its result |
| `status.incident` | object | the open incident, when there is one |

When `Discover` fails, `status.group.seen` is false and `status.group.observedAt` stays at the last successful
read. The Pod list is the last one read. A reader uses `seen` and `observedAt` to tell a current list from a
stale one.

`status.members[].state` uses `candidate`, `admitted`, `excluded` or `rejected`. `status.pods[].members` is the
Pod-to-member mapping. A member name is the engine's own name, such as a rank. The controller copies it from the
engine driver and does not interpret it. A Pod with no members has an empty list. The engine plugin infers the
layout from the Pods; the observed mapping is in the status.

`status.plan.disposition` says what the controller did with the plan:

| Disposition | Meaning |
|---|---|
| `proposed` | the policy returned the plan; the controller has not sent it |
| `waiting` | the plan is `Wait`; the controller is running a deadline |
| `sent` | the plan became a reconfig and `Apply` was called |
| `succeeded` | the reconfig succeeded; a `Verify` may follow |
| `failed` | the reconfig failed, or `Apply` returned an error |
| `dropped` | the controller did not send the plan, for example because a participant is unreadable |
| `none` | the plan is `Healthy` |

`status.lastAction.kind` is one of `Probe`, `Apply`, `Verify`, `SetActivePorts`, `Reset`, `ResetAll` or
`Release`. `status.lastAction.result` is one of `InProgress`, `Succeeded`, `Failed`, `Unsupported` or
`Unknown`.

Conditions:

| Condition | True when | Reasons |
|---|---|---|
| `Accepted` | the spec is valid, the plugins are registered, the workload object with the same name exists, and the engine plugin can infer a layout | `Valid`, `InvalidSpec`, `UnsupportedPlugin`, `TargetNotFound`, `EngineContainerNotFound`, `EngineLayoutUnknown` |
| `Ready` | the phase is `serving` and the last poll read the group | `Serving`; false with `Starting`, `Recovering`, `Unseen`, `WorkloadRecreating`, `RecreateStopped` |
| `Progressing` | a phase deadline or an action is in flight | `Starting`, `Recovering`, `ReconfigInFlight`, `Verifying`, `RestoringCapacity` |
| `Degraded` | the group serves below full, is unseen, or the workload stopped recreating it | `BelowFull`, `Unseen`, `RecreateStopped` |

### Types

```go
package v1alpha1

import (
    metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=eg,categories=llm-d
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EngineGroup struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`

    Spec   EngineGroupSpec   `json:"spec"`
    Status EngineGroupStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type EngineGroupList struct {
    metav1.TypeMeta `json:",inline"`
    metav1.ListMeta `json:"metadata,omitempty"`
    Items           []EngineGroup `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="self.workload == oldSelf.workload",message="workload plugin is immutable"
// +kubebuilder:validation:XValidation:rule="self.engine == oldSelf.engine",message="engine plugin is immutable"
type EngineGroupSpec struct {
    Workload string         `json:"workload"`
    Engine   string         `json:"engine"`
    Recovery RecoveryPolicy `json:"recovery"`
}

type RecoveryPolicy struct {
    PollInterval     metav1.Duration `json:"pollInterval"`
    DiagnosisTimeout metav1.Duration `json:"diagnosisTimeout"`
    ApplyTimeout     metav1.Duration `json:"applyTimeout"`
    VerifyTimeout    metav1.Duration `json:"verifyTimeout"`
    UnseenTimeout    metav1.Duration `json:"unseenTimeout"`
    FlapWindow       metav1.Duration `json:"flapWindow"`
    // +kubebuilder:validation:Enum=reset-pod;reset-all;release
    CapacityRestore string `json:"capacityRestore"`
}

type EngineGroupStatus struct {
    ObservedGeneration int64              `json:"observedGeneration,omitempty"`
    Phase              string             `json:"phase,omitempty"`
    Reason             string             `json:"reason,omitempty"`
    Since              *metav1.Time       `json:"since,omitempty"`
    Conditions         []metav1.Condition `json:"conditions,omitempty"`
    Group              GroupStatus        `json:"group,omitempty"`
    Pods               []PodStatus        `json:"pods,omitempty"`
    Members            []MemberStatus     `json:"members,omitempty"`
    Plan               *PlanStatus        `json:"plan,omitempty"`
    LastAction         *ActionStatus      `json:"lastAction,omitempty"`
    Incident           *IncidentStatus    `json:"incident,omitempty"`
}

type GroupStatus struct {
    ObservedAt      *metav1.Time `json:"observedAt,omitempty"`
    Seen            bool         `json:"seen"`
    Recreating      bool         `json:"recreating,omitempty"`
    RecreateStopped bool         `json:"recreateStopped,omitempty"`
    Message         string       `json:"message,omitempty"`
}

type PodStatus struct {
    Name        string   `json:"name"`
    UID         string   `json:"uid"`
    Index       int32    `json:"index"`
    Node        string   `json:"node,omitempty"`
    State       string   `json:"state"`
    Identity    string   `json:"identity"`
    Members     []string `json:"members,omitempty"`
    ActivePorts []int32  `json:"activePorts,omitempty"`
}

type MemberStatus struct {
    ID       string `json:"id"`
    Pod      string `json:"pod"`
    Port     int32  `json:"port,omitempty"`
    State    string `json:"state"`
    Serving  bool   `json:"serving,omitempty"`
    Terminal bool   `json:"terminal,omitempty"`
    Unknown  bool   `json:"unknown,omitempty"`
    Joinable bool   `json:"joinable,omitempty"`
    Detail   string `json:"detail,omitempty"`
}

type PlanStatus struct {
    Kind         string       `json:"kind"`
    Reason       string       `json:"reason,omitempty"`
    Participants []string     `json:"participants,omitempty"`
    Remove       []string     `json:"remove,omitempty"`
    Add          []string     `json:"add,omitempty"`
    Disposition  string       `json:"disposition,omitempty"`
    ObservedAt   *metav1.Time `json:"observedAt,omitempty"`
}

type ActionStatus struct {
    Kind       string       `json:"kind"`
    ReconfigID string       `json:"reconfigID,omitempty"`
    Pods       []string     `json:"pods,omitempty"`
    StartedAt  *metav1.Time `json:"startedAt,omitempty"`
    FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
    Result     string       `json:"result,omitempty"`
    Message    string       `json:"message,omitempty"`
}

type IncidentStatus struct {
    ID       string       `json:"id"`
    Opened   *metav1.Time `json:"opened"`
    Cause    string       `json:"cause"`
    Affected []string     `json:"affected,omitempty"`
    Pods     []string     `json:"pods,omitempty"`
    Nodes    []string     `json:"nodes,omitempty"`
}
```

### Example

The status below is what IRO writes after a fault. Users create only the metadata and spec.

```yaml
apiVersion: iro.llm-d.ai/v1alpha1
kind: EngineGroup
metadata:
  name: llama-70b
  namespace: llm-d
  uid: 1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d
  generation: 1
  creationTimestamp: "2026-12-14T09:55:00Z"
spec:
  workload: lws
  engine: vllm
  recovery:
    pollInterval: 1s
    diagnosisTimeout: 75s
    applyTimeout: 90s
    verifyTimeout: 2m
    unseenTimeout: 10m
    flapWindow: 2m
    capacityRestore: reset-pod
status:
  observedGeneration: 1
  phase: recovering
  reason: dp3 is dead; survivors paused
  since: "2026-12-14T10:00:05Z"
  conditions:
  - type: Accepted
    status: "True"
    reason: Valid
    message: spec accepted
    lastTransitionTime: "2026-12-14T09:55:00Z"
    observedGeneration: 1
  - type: Ready
    status: "False"
    reason: Recovering
    message: group is recovering
    lastTransitionTime: "2026-12-14T10:00:05Z"
    observedGeneration: 1
  - type: Progressing
    status: "True"
    reason: ReconfigInFlight
    message: reconfig iro-ft-7c1e is in flight
    lastTransitionTime: "2026-12-14T10:00:08Z"
    observedGeneration: 1
  - type: Degraded
    status: "True"
    reason: BelowFull
    message: dp3@identity-d1 is terminal
    lastTransitionTime: "2026-12-14T10:00:05Z"
    observedGeneration: 1
  group:
    observedAt: "2026-12-14T10:00:08Z"
    seen: true
    recreating: false
    recreateStopped: false
  pods:
  - name: llama-70b-0
    uid: a1
    index: 0
    node: gpu-node-1
    state: Ready
    identity: identity-a1
    members: [dp0]
    activePorts: [8000]
  - name: llama-70b-0-1
    uid: b1
    index: 1
    node: gpu-node-2
    state: Ready
    identity: identity-b1
    members: [dp1]
    activePorts: [8001]
  - name: llama-70b-0-2
    uid: c1
    index: 2
    node: gpu-node-3
    state: Ready
    identity: identity-c1
    members: [dp2]
    activePorts: [8002]
  - name: llama-70b-0-3
    uid: d1
    index: 3
    node: gpu-node-4
    state: Terminating
    identity: identity-d1
    members: [dp3]
    activePorts: []
  members:
  - id: dp0@identity-a1
    pod: llama-70b-0
    port: 8000
    state: admitted
    serving: true
  - id: dp1@identity-b1
    pod: llama-70b-0-1
    port: 8001
    state: admitted
    serving: true
  - id: dp2@identity-c1
    pod: llama-70b-0-2
    port: 8002
    state: admitted
    serving: true
  - id: dp3@identity-d1
    pod: llama-70b-0-3
    port: 8003
    state: admitted
    terminal: true
  plan:
    kind: Change
    reason: dp3 is dead; survivors paused
    participants: [dp0@identity-a1, dp1@identity-b1, dp2@identity-c1]
    remove: [dp3@identity-d1]
    disposition: sent
    observedAt: "2026-12-14T10:00:08Z"
  lastAction:
    kind: Apply
    reconfigID: iro-ft-7c1e
    startedAt: "2026-12-14T10:00:08Z"
    result: InProgress
    message: 3 of 3 participants accepted
  incident:
    id: inc-7c1e
    opened: "2026-12-14T10:00:05Z"
    cause: dp3 is dead; survivors paused
    affected: [dp3@identity-d1]
    pods: [llama-70b-0-3]
    nodes: [gpu-node-4]
```

The EngineGroup name is also the workload object name. The `lws` workload plugin watches the
`LeaderWorkerSet` named `llama-70b` in namespace `llm-d`. `status.pods[].members` shows the Pod-to-rank
mapping. `status.plan` is the current recovery plan, and `status.lastAction` is the reconfig it turned into.

```text
$ kubectl get eg -n llm-d
NAME        PHASE       READY   AGE
llama-70b   recovering  False   12m
```

### Validation

- `metadata.name` is the target workload object name. It must be a DNS label. Kubernetes keeps it unique in the
  namespace.
- `spec.workload` and `spec.engine` are required. An unknown plugin name sets `Accepted=False` with
  `UnsupportedPlugin`.
- The target is the workload object with the same name and namespace as the EngineGroup. The workload plugin
  validates the target kind and existence. A missing target sets `Accepted=False` with `TargetNotFound`.
- `spec.workload` and `spec.engine` are immutable. A different workload or engine needs a new EngineGroup, which
  prevents a step that started on one target from finishing against another after a spec edit.
- Recovery durations must be positive. `verifyTimeout` and `unseenTimeout` may be zero. The controller validates
  the values and sets `Accepted=False` with `InvalidSpec` when they are wrong. There is no manager fallback.
- The engine plugin infers the member layout from the Pods. If it cannot, the EngineGroup sets
  `Accepted=False` with `EngineLayoutUnknown` and the controller makes no engine or workload call.
- The workload plugin resolves the engine container names from the target annotation, the workload flag or every
  container, in that order. A named container missing from the target's Pods sets `Accepted=False` with
  `EngineContainerNotFound`.
- One EngineGroup exists per workload name. Because the target is `metadata.name`, two EngineGroups cannot
  target the same workload. There is no duplicate-target guard.

### Relationship to the journal

The EngineGroup status is a projection for people and automation. The journal stays the source of truth. The
controller does not use its own status to make recovery decisions. It reads the existing status only to avoid
unnecessary writes and to preserve fields such as `lastAction`.

| Question | Answered by |
|---|---|
| What was IRO doing? | the journal, `ConfigMap/<name>-ft-state` |
| What does IRO see in the current poll? | the live `Discover` and `Observe` calls |
| What does IRO plan and what did it last do? | the EngineGroup status |
| What happened over time? | events, metrics and incident history |

Keeping the journal separate means a status write can fail without stopping recovery. A user edit to the
EngineGroup spec does not conflict with a journal save. A group moved from the old deployment keeps its record
because the journal name is the target name.

The journal is owned by the target workload. Deleting the EngineGroup stops the loop; recreating the
EngineGroup with the same name resumes from the record.

### Lifecycle

The controller does not add a finalizer. Deleting an EngineGroup stops the session at the next reconcile. An
action already in flight finishes, and the controller sends nothing else for that object. Deletion does not
reset, release or otherwise change the target or its Pods. The journal belongs to the target, so it survives.

A deleted EngineGroup that is recreated with the same name starts a new session and loads the same journal. If
the target was deleted too, the journal is gone and the new session starts in `starting`.

If the target is missing, the EngineGroup keeps `Accepted=False` with `TargetNotFound` and the controller
retries on the poll interval. It never creates a target.

## Controller architecture

```text
manager
  cache: EngineGroup objects in the managed namespace
  reconciler: one queue for EngineGroup keys
  sessions: map[namespaced name]*session
    session
      engine plugin
      workload plugin
      journal
      controller (phases, deadlines, checks, actions)
      last status snapshot
```

The manager uses the existing per-group controller. The reconciler owns object lifecycle, plugin construction,
status projection and polling. The per-group controller still owns phases, deadlines, the journal, checks and
actions.

The manager's cache is restricted to `--namespace`, so it holds the EngineGroup objects only. The workload and journal
use the API reader and writer directly, as they do in the current implementation.

| Piece | Responsibility |
|---|---|
| `EngineGroupReconciler` | watches EngineGroups, validates specs, resolves the workload and engine plugins, starts and stops sessions, runs one step per reconcile, writes status |
| `session` | holds the engine, workload, journal, `Config` and `Controller` for one EngineGroup |
| `enginefault.Controller` | the existing `Step` state machine |
| plugin factories | build an engine or workload from manager-wide options |
| `journal.Journal` | the durable `Record` for one group |
| status projector | maps a controller snapshot to `EngineGroupStatus` |

### Sessions

A session is created on the first reconcile for an EngineGroup and kept in memory between polls. It holds the loaded
journal version and the in-memory state that must survive between steps, such as the deadline restart after a
leader change.

| Event | Session action |
|---|---|
| EngineGroup created | create a session; load the journal |
| EngineGroup generation changed | stop the old session; create a new one; load the same journal |
| EngineGroup status changed | nothing; status writes do not increment the generation |
| EngineGroup deleted | stop the session; return |
| journal conflict | stop the session; the next reconcile loads the saved record |
| plugin, target or engine layout invalid | stop the session; no engine or workload calls |

The session map is keyed by namespaced name and records the EngineGroup UID. A recreated EngineGroup with the
same name replaces the old session.

With `--ft-dry-run`, each session uses an in-memory journal and skips actions, as the current runner does. The
status still projects what the dry run would do.

### Plugin configuration

The EngineGroup selects the engine and workload plugins by name. The spec has no plugin parameters.

```go
type EngineFactory interface {
    BindFlags(flags *flag.FlagSet)
    New() (engine.Engine, error)
}

type WorkloadFactory interface {
    BindFlags(flags *flag.FlagSet)
    New(reader client.Reader, writer client.Client, group GroupOptions) (workload.Workload, journal.Journal, error)
}

type GroupOptions struct {
    Namespace string
    Name      string
}
```

`GroupOptions.Name` is the EngineGroup name, which is also the workload object name. The workload factory builds
the target from its known kind and reads it in that namespace. The engine factory builds one engine instance;
the engine plugin infers each group's layout from the Pods passed to `Observe`.

The engine plugin needs the Pod container arguments and ports to infer ranks and ports. `workload.Pod` gains a
neutral container view:

```go
type Container struct {
    Name  string
    Args  []string
    Env   map[string]string
    Ports []int32
}

type Pod struct {
    ...
    EngineContainers []Container
}
```

The workload plugin fills `EngineContainers` for the containers it treats as engine containers. The engine plugin
parses its own arguments from them. The controller never reads this data. The engine plugin reports
`EngineLayoutUnknown` when it cannot infer the layout.

Plugin configuration that is not per group stays in manager-wide flags:

| Source | Holds |
|---|---|
| workload plugin flags | default engine container names; a target annotation overrides them |
| engine plugin flags | API key, TLS, client timeout, and any base port the engine cannot infer |
| manager flags | namespace, leader election, dry run, status interval |

Flag changes in the deployment:

| Flag | Change |
|---|---|
| `--lws-namespace`, `--lws-name` | replaced by the EngineGroup namespace and `metadata.name` |
| `--lws-engine-containers` | default; the target annotation `llm-d.ai/engine-containers` overrides it |
| `--vllm-ranks-per-pod`, `--vllm-api-port` | removed; the engine plugin infers them from the Pods |
| `--vllm-store-port` | engine-wide default when the store port is not inferred |
| `--engine`, `--workload` | removed; `spec.engine` and `spec.workload` select the plugins |
| `--ft-*` timeouts | removed; `spec.recovery` is required |
| `--leader-election-id` | one per manager; the Lease is namespaced |

#### Container identity

The engine container names are a workload setting, not an engine selector.

`spec.engine` selects the engine plugin and the protocol it speaks. The workload plugin hashes the named
containers into `Pod.Identity`; a container restart or replacement changes the identity, which the controller
reads as lost members.

The workload plugin resolves the list in this order:

1. The target object's annotation `llm-d.ai/engine-containers`, a non-empty comma-separated list.
2. The workload plugin's `--lws-engine-containers` flag.
3. Every container.

If the annotation is absent or empty, the workload plugin uses the flag. If the flag is empty, every container
counts. A sidecar restart then changes `Pod.Identity`, the controller treats the existing members as lost, and
the group can be reset. The rule reads the target object's annotation; an annotation on the Pod template alone
is not used.

The annotation lives on the workload object, next to the container names it describes:

```yaml
apiVersion: leaderworkerset.x-k8s.io/v1
kind: LeaderWorkerSet
metadata:
  name: llama-70b
  namespace: llm-d
  annotations:
    llm-d.ai/engine-containers: vllm
```

The list cannot replace `spec.engine`. A container named `vllm` can run a proxy or another engine, and the same
engine can run in a container named `engine` or `server`. The engine plugin selection stays explicit. The list
also cannot be inferred from `spec.engine`: deployments rename containers, and leader and worker templates can
name them differently.

The workload plugin validates the list when it builds the session and against each Pod in `Discover`. A named
container that is missing sets `Accepted=False` with `EngineContainerNotFound`, not a fallback to every
container. The controller never reads the list.

### Journal

The journal path stays `ConfigMap/<name>-ft-state`, where `<name>` is the EngineGroup name and the target name.
The owner reference is the target workload. The version remains `<resourceVersion>/<digest>`. The record format
does not change, so a group moved from the old deployment is adopted.

### Telemetry

Telemetry becomes per group.

- A recorder is created with a group identity, and every log line, metric and Event carries it.
- The `group` metric label is `<namespace>/<name>`.
- Kubernetes Events are emitted on the EngineGroup, so `kubectl describe eg` shows the incident series for the group.
- Incident history stays in `ConfigMap/<name>-ft-incidents`, owned by the target.
- Manager readiness becomes: the cache is synced, and every active session has completed a step within a stale
  threshold derived from its timeouts. With no EngineGroups the manager is ready. An invalid EngineGroup does not
  affect manager readiness; its `Accepted` condition reports the problem.

Status is a current projection written only by the leader. Events, metrics and incident history are best-effort
history.

## Reconcile loop

### Events and queueing

The manager watches EngineGroups in its namespace. The cache is limited to that namespace. The primary watch uses a
predicate that passes create and delete events, and update events where `metadata.generation` changed. A status
write changes `metadata.resourceVersion` and leaves the generation alone, so it does not enqueue another
reconcile.

Each reconcile returns `RequeueAfter: pollInterval`. That requeue is the poll. A spec edit can make the next
reconcile happen sooner; it does not replace the poll.

The reconciler runs with `MaxConcurrentReconciles` greater than one. Two EngineGroups can step at the same time. The
controller-runtime queue serializes reconciles for the same EngineGroup.

### One reconcile

```go
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    var eg irov1alpha1.EngineGroup
    if err := r.Get(ctx, req.NamespacedName, &eg); err != nil {
        if apierrors.IsNotFound(err) {
            r.sessions.Stop(req.NamespacedName)
            return ctrl.Result{}, nil
        }
        return ctrl.Result{}, err
    }

    if !eg.DeletionTimestamp.IsZero() {
        r.sessions.Stop(req.NamespacedName)
        return ctrl.Result{}, nil
    }

    resolved, condition := r.resolve(ctx, &eg)
    if condition != nil {
        r.sessions.Stop(req.NamespacedName)
        r.writeStatus(ctx, &eg, condition)
        return ctrl.Result{RequeueAfter: r.defaultPollInterval}, nil
    }

    session, err := r.sessions.GetOrCreate(ctx, &eg, resolved)
    if err != nil {
        r.writeStatus(ctx, &eg, invalid(err))
        return ctrl.Result{RequeueAfter: r.defaultPollInterval}, nil
    }

    stepCtx, cancel := context.WithTimeout(ctx, session.Config.ApplyTimeout)
    stepErr := session.Controller.Step(stepCtx)
    cancel()

    if errors.Is(stepErr, journal.ErrConflict) {
        r.sessions.Stop(req.NamespacedName)
        return ctrl.Result{RequeueAfter: session.Config.PollInterval}, nil
    }
    if stepErr != nil {
        ctrl.LoggerFrom(ctx).Error(stepErr, "step failed", "group", session.ID)
    }

    r.writeStatus(ctx, &eg, session.Snapshot())
    return ctrl.Result{RequeueAfter: session.Config.PollInterval}, nil
}
```

`writeStatus` logs its own failure and returns no error. `GetOrCreate` compares the stored EngineGroup UID and
generation; a mismatch stops the old session and creates a new one with the same journal.

`resolve` performs these checks:

1. The workload and engine plugin names are registered.
2. The workload plugin can build and read the target with the EngineGroup's name in its namespace, and can
   resolve its engine container names.
3. The recovery values are valid.
4. The engine plugin can infer a member layout from the target's Pods.

A failure at any step sets `Accepted=False` with a reason and a message. The session does not start. No engine
or workload call is made.

### One step

Each reconcile runs one `Step`. The per-group sequence is unchanged:

| Step | The controller | Status it updates |
|---|---|---|
| 1 | `Discover` the Pods and compare them with the journal | `group`, `pods` |
| 2 | in `starting`: wait for every member, admit them on a `Healthy` plan | `phase`, `members` |
| 3 | `Observe` the members and match them to Pods | `members`, Pod member lists |
| 4 | check C1, C4 and C5 | conditions |
| 5 | ask the policy for `Plan`, or for `Progress` while a reconfig runs | `plan` |
| 6 | send a reconfig, verify one that succeeded, or reset | `plan.disposition`, `lastAction` |
| 7 | restore capacity | `lastAction` |
| 8 | save the record, then open the admitted ports | `lastAction`, `members` |
| 9 | project the record and the last poll into status | all fields |

The per-group phases, deadlines, checks and actions are described in [the controller page](../components/controller.md).
This design changes who drives `Step` and where the status goes. `Step` keeps its `error` result; the controller
keeps the last plan and action in the session snapshot for the status projector. The journal does not store
them.

### Status writes

Status is written after the step, including when the step returned an error. The writer:

1. Builds the desired status from the session snapshot and the EngineGroup generation.
2. Compares it with the existing status, ignoring `observedAt`, `since` and condition `lastTransitionTime`.
3. Writes immediately when a phase, condition, plan, action, Pod or member changed.
4. Writes a refresh with only new timestamps at most once per `--ft-status-interval`, default 10s.
5. Uses the status subresource with the resourceVersion it read.
6. Logs a failure and continues. A status failure does not change recovery.

While a reconfig is in flight, the projector builds `status.plan` from the saved reconfig and sets its
disposition to `sent`. The session keeps the last plan after the reconfig ends, so the status shows `succeeded`
or `failed` until the policy returns another plan. When the snapshot has no action yet, the writer keeps the
existing `lastAction`, so a new leader does not erase the previous leader's last action before it performs one
of its own.

A status conflict means the object changed during the step. The reconciler returns immediately, reads the new
spec and runs the next step with it. The journal save in the step used the old spec; the workload and engine
plugin names are immutable, so the new spec cannot point the same session at another workload.

`status.observedGeneration` is set to the generation read at the start of the reconcile. A consumer can compare
it with `metadata.generation` to tell whether the status describes the current spec.

### Errors and retries

| Error | Handling |
|---|---|
| `Get` of the EngineGroup fails | return the error; controller-runtime backs off |
| spec invalid, target missing, engine container missing or engine layout unknown | `Accepted=False`; no session; retry on the poll interval |
| plugin factory fails | `Accepted=False` with `InvalidSpec`; no session; retry on the poll interval |
| `Step` returns a workload or engine error | the step has already saved and recorded what it attempted; log it; retry on the poll interval |
| `Step` returns `journal.ErrConflict` | drop the session; load again on the next reconcile |
| status write fails | log it; recovery continues; retry on the next poll |
| status write conflicts | requeue immediately; the next reconcile reads the new spec |

Engine and workload errors stay inside the state machine. They do not become reconcile errors, so
controller-runtime's backoff does not replace the controller's own deadlines.

### Deletion

A delete event stops the session and returns. No finalizer is set. An action already in flight finishes. The
controller sends nothing else for that EngineGroup. Deleting an EngineGroup does not reset, release or delete
the target or its Pods.

A later EngineGroup with the same name resumes from the journal. If the operator is down when the EngineGroup
is deleted, nothing acts on the group; the deletion completes without the operator.

### Leader change and conflicts

The manager keeps leader election. Only the leader runs the reconciler. A new leader starts with an empty
session map. The first reconcile for each EngineGroup loads the journal and continues the recovery, including an
in-flight reconfig and its deadlines. The EngineGroup status keeps the previous leader's projection until the new
leader writes a new one.

A journal save that conflicts drops the session. The next reconcile loads the record another writer saved and
continues from it. The same journal rule applies to every group in the namespace.

## RBAC

The manager uses a namespaced Role. It cannot read or write EngineGroups, Pods, ConfigMaps or Leases in another
namespace. The CRD is installed by a cluster administrator and is not part of the manager's permissions.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: llm-d-resiliency-operator
  namespace: llm-d
rules:
- apiGroups: ["iro.llm-d.ai"]
  resources: ["enginegroups"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["iro.llm-d.ai"]
  resources: ["enginegroups/status"]
  verbs: ["get", "update", "patch"]
- apiGroups: ["leaderworkerset.x-k8s.io"]
  resources: ["leaderworkersets"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "patch", "delete"]
- apiGroups: [""]
  resources: ["configmaps"]
  verbs: ["get", "create", "update", "patch"]
- apiGroups: ["coordination.k8s.io"]
  resources: ["leases"]
  verbs: ["get", "create", "update"]
- apiGroups: ["", "events.k8s.io"]
  resources: ["events"]
  verbs: ["create", "patch"]
```

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: llm-d-resiliency-operator
  namespace: llm-d
subjects:
- kind: ServiceAccount
  name: llm-d-resiliency-operator
  namespace: llm-d
roleRef:
  kind: Role
  name: llm-d-resiliency-operator
  apiGroup: rbac.authorization.k8s.io
```

| Rule | Why |
|---|---|
| `enginegroups` get, list, watch | the cache |
| `enginegroups/status` get, update, patch | the status projection |
| `leaderworkersets` get | the LWS workload reads the target spec |
| `pods` get, list, patch, delete | `Discover`, `SetActivePorts`, `Reset` and `ResetAll` |
| `configmaps` get, create, update, patch | the journal and incident history |
| `leases` get, create, update | leader election |
| `events` create, patch | incident and phase Events on the EngineGroup |

If the manager runs in a separate operator namespace, the Lease rule moves to a Role and RoleBinding in that
namespace. The Role in the managed namespace keeps the EngineGroup, workload, Pod, ConfigMap and Event rules,
and drops the Lease rule. Add the Event rule to the operator namespace Role if leader election emits Events
there.

The workload and engine plugins may need additional permissions, such as reading a Secret for an API key. Those
permissions belong in the Role next to the plugin that needs them.

## Deployment

Install the CRD once:

```sh
kubectl apply -f deploy/kubernetes/crd.yaml
```

Create the managed namespace and the RBAC:

```sh
kubectl create namespace llm-d
kubectl apply -f deploy/kubernetes/rbac.yaml
```

The Deployment runs in the managed namespace:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: llm-d-resiliency-operator
  namespace: llm-d
spec:
  replicas: 1
  selector:
    matchLabels:
      control-plane: controller-manager
  template:
    metadata:
      labels:
        control-plane: controller-manager
    spec:
      serviceAccountName: llm-d-resiliency-operator
      containers:
      - name: manager
        image: ghcr.io/<registry-owner>/llm-d-resiliency-operator:dev
        args:
        - --leader-elect
        - --leader-election-id=llm-d-resiliency-operator-leader
        - --leader-election-namespace=llm-d
        - --namespace=llm-d
        - --enable-engine-ft
        - --ft-status-interval=10s
```

`--namespace` defaults to the value of `POD_NAMESPACE` from the downward API. `--leader-election-namespace`
defaults to the same value. The example sets both explicitly. A manifest that relies on the defaults adds a
`POD_NAMESPACE` environment variable from `metadata.namespace`.

| Manager flag | Default | Meaning |
|---|---|---|
| `--namespace` | `POD_NAMESPACE` | the one namespace the manager watches |
| `--leader-election-namespace` | `POD_NAMESPACE` | the namespace of the leader-election Lease |
| `--ft-status-interval` | 10s | how often a status refresh with only new timestamps is written |
| `--ft-dry-run` | false | decide as usual, but only log what recovery would do |
| `--enable-engine-ft` | false | turns the controller on |

Plugin flags cover values shared by every group: the engine plugin's credentials, TLS and client timeout, and
the workload plugin's default engine container names. A target annotation can override the container names per
workload. They are not in the EngineGroup spec.

`replicas: 1` is enough for a leader-elected manager. `replicas: 2` provides failover; the second replica stays
idle until it acquires the Lease. Two managers must not watch the same namespace with different Lease names.

Create one EngineGroup per workload, with the same name as the workload object. The example in [the API
section](#example) enrolls an LWS. The manager starts the group without a restart.

## Safety

| Rule | How this design keeps it |
|---|---|
| One writer per group | one leader per manager, one manager per namespace, one EngineGroup per workload name |
| The journal is saved before every action | the per-group `Step` is unchanged |
| One reconfig in flight | the per-group `Step` is unchanged |
| No action on a group the controller cannot see | an invalid spec, missing target, missing engine container or unknown engine layout starts no session; `Step` keeps its unseen rules |
| Status is not an input to recovery | the controller reads the journal and the live group; it reads status only to avoid unnecessary writes and to preserve presentation fields |
| Namespace isolation | the cache and Role are namespaced; the target has the EngineGroup's namespace |
| Engine and workload neutrality | the API exposes plugin names; the target is `metadata.name`; sessions use the existing contracts |
| Deleting an EngineGroup is not a recovery action | deletion stops the loop and leaves the target and the journal alone |
| A wrong plugin cannot act | an unknown plugin, invalid recovery, missing engine container or unknown engine layout sets `Accepted=False` and starts no session |

## Migration

The old and new managers can write the same journal. Stop the old manager before starting the new one. Two
managers with different Lease names would both act on the same group.

1. Install the CRD and the new Role.
2. Scale the per-group Deployment to zero. Its Lease is released.
3. Create one EngineGroup per LWS, with `metadata.name` equal to the old `--lws-name`, `spec.workload: lws` and
   `spec.engine: vllm`. The engine plugin infers ranks and ports from the Pods. `--lws-engine-containers` becomes
   a manager-wide workload flag; `--vllm-ranks-per-pod` and `--vllm-api-port` are removed; `--vllm-store-port`
   stays engine-wide when the store port is not inferred.
4. Deploy the new manager in the namespace.
5. Check that each EngineGroup reaches `Accepted=True` and that the phase matches the old journal. The manager
   adopts `ConfigMap/<name>-ft-state` as it is.
6. Remove the old per-group Deployments, ServiceAccounts, Roles and RoleBindings.

For rollback, scale the new manager to zero and restore the old Deployment. The journal format is unchanged. The
old manager ignores the EngineGroups.

The e2e manifests change in the same way: one manager for the namespace, one EngineGroup per LWS with the LWS
name, and one Role that includes the EngineGroup rules.

## Implementation plan

| Step | Files | Result |
|---|---|---|
| 1. API and CRD | `api/v1alpha1/`, generated deepcopy, `deploy/kubernetes/crd.yaml`, Makefile `generate` and `manifests` targets | the object can be applied and inspected |
| 2. Reconciler and sessions | `internal/controller/enginefault/reconciler.go`, `session.go`, `setup.go`, `cmd/main.go` | one manager runs many EngineGroups |
| 3. Plugin selection and inference | engine and workload factory interfaces, `workload.Pod.EngineContainers`, LWS and vLLM layout inference | the EngineGroup spec has no plugin parameters |
| 4. Status projection | snapshot types in `enginefault`, status writer in the reconciler, `internal/telemetry` per-group recorder | `kubectl get eg` and `describe` show health |
| 5. Deployment and e2e | `deploy/kubernetes/`, `hack/e2e/` | the reference deployment uses one manager per namespace |
| 6. Docs | controller, journal, telemetry, workloads and getting-started pages | the published docs describe the deployed behavior |

Acceptance tests:

- one manager reconciles two EngineGroups in one namespace, and a fault in each recovers without a restart
- adding an EngineGroup starts a group; deleting it stops the group and leaves the target alone
- an EngineGroup in another namespace is not seen by the manager
- an EngineGroup whose name does not match a workload reports `TargetNotFound`
- an EngineGroup with an unknown engine layout reports `EngineLayoutUnknown` and makes no engine or workload call
- an invalid spec starts no session and makes no engine or workload call
- a spec generation change reloads the journal and keeps the phase
- a journal conflict drops the session and the next reconcile continues from the saved record
- a leader change resumes an in-flight reconfig from the journal
- the manager's readiness follows the active sessions, and is ready with no EngineGroups
