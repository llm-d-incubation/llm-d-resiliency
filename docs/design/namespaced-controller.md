# Namespaced multi-group controller

- **Status:** Draft
- **Date:** 2026-12-14

## Summary

The existing deployment runs one manager process per engine group. Each process takes the group's namespace and
name as flags, holds its own leader-election lease, and polls one workload. A second group means a second
Deployment, ServiceAccount, Role and lease.

This design runs one namespaced manager per namespace. The manager reconciles `EngineGroup` objects. Each
object enrolls the workload object with the same name and reports the group's health, the current recovery plan
and the last action. The manager keeps one controller per object and one journal per group, woken by events and held
to a backstop read. Adding a group is a new object; the manager does not restart.

| Goal | Check |
|---|---|
| Many groups per manager | one Deployment and one lease manage N `EngineGroup` objects |
| One namespaced controller | the manager watches one namespace with a namespaced Role |
| Enrollment is explicit | deleting or adding an object starts or stops one group without touching the others |
| Health is visible | `kubectl get eg` and `kubectl describe eg` show the workload, phase, plan and last action |
| Faults wake the loop | a target Pod change or a fault Event starts a step for its group before the backstop fires |
| Every duration bounds a wait | each remaining timeout bounds a wait the controller is in, and none sets how often a group is read |
| One policy per namespace | every group reads the same ConfigMap, so changing a wait is one edit |
| Recovery decisions are unchanged | phases, checks C1-C8, reconfigs and resets stay as they are; `confirmWindow` replaces the gate the per-group controller derived from the read interval |
| Existing journals are adopted | a group moved from the old deployment continues from its saved record |

Non-goals for this version:

- watching `EngineGroup` objects in several namespaces from one manager
- storing the journal in the `EngineGroup` status
- several engine groups behind one target, such as a prefill group and a decode group
- an engine calling the manager over the network: the fault path goes through the Kubernetes API
- several recovery policies in one namespace: one ConfigMap applies to every group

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
| Trigger | what makes the manager run a step for a group: an event, a deadline or the backstop |
| Backstop | the manager-wide timer that reads a group when no trigger arrived |
| Policy ConfigMap | the ConfigMap that holds the waits every group in the namespace uses |
| Confirm window | how long one plan must hold before a reconfig is sent |
| Reporter | the container beside the engine that turns an engine fault into a Kubernetes Event |

## Deployment topology

The CRD is a cluster-scoped API definition. Every other object is namespaced. The reference deployment puts the
manager in the namespace it manages. That keeps the ServiceAccount, Role, RoleBinding and leader-election Lease
in one namespace.

| Object | Namespace | Made by |
|---|---|---|
| `CustomResourceDefinition/enginegroups.iro.llm-d.ai` | cluster | a cluster administrator, once per cluster |
| Namespace `llm-d` | | a cluster administrator |
| Deployment, ServiceAccount, Role, RoleBinding | `llm-d` | the installation |
| Reporter ServiceAccount, Role and RoleBinding | `llm-d` | the installation, in the namespace of the targets |
| Lease | `llm-d` | the manager, through controller-runtime |
| `EngineGroup` | `llm-d` | the user or a chart, one per workload name |
| Target workload object | `llm-d` | the user or a chart, with the same name as the EngineGroup |
| Journal and incident ConfigMaps | `llm-d` | the manager |
| Policy ConfigMap | `llm-d` | the installation |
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

The target is the workload object with the same name and namespace as the EngineGroup. The workload plugin knows
the target kind. The spec has no target name, kind, API version or namespace, and no per-group plugin
parameters. The target namespace is the EngineGroup namespace.

`spec.workload` and `spec.engine` are plugin names. The controller reads only `metadata.name`, `spec.workload` and
`spec.engine` from the object. The engine plugin infers ranks, ports and layout from the Pods. The workload
plugin uses its manager-wide options for workload-specific behavior. The waits are in the
[recovery policy](#recovery-policy).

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
| `Progressing` | a phase deadline or an action is in flight | `Starting`, `Recovering`, `ReconfigInFlight`, `Verifying`, `RestoringCapacity`; false with `Idle` |
| `Degraded` | the group serves below full, is unseen, or the workload stopped recreating it | `BelowFull`, `Unseen`, `RecreateStopped`; false with `Full` |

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
    Workload string `json:"workload"`
    Engine   string `json:"engine"`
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
retries on the backstop. It never creates a target.

## Recovery policy

The waits a group uses are in one ConfigMap per managed namespace. The EngineGroup holds the plugins and the
target name; the ConfigMap holds how long the controller waits.

`--ft-config` names the ConfigMap, `iro-ft-config` by default, in the managed namespace:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: iro-ft-config
  namespace: llm-d
data:
  confirmWindow: 2s
  diagnosisTimeout: 75s
  applyTimeout: 90s
  verifyTimeout: 2m
  unseenTimeout: 10m
  flapWindow: 2m
  capacityRestore: reset-pod
  backstopInterval: 10s
```

| Key | Default | Bounds |
|---|---|---|
| `confirmWindow` | 2s | how long one plan must hold before a reconfig is sent |
| `diagnosisTimeout` | 75s | time in `recovering` without a reconfig |
| `applyTimeout` | 90s | time a reconfig may stay in flight |
| `verifyTimeout` | 2m | how long a failed check after a reconfig is retried; `0` resets on the first failure |
| `unseenTimeout` | 10m | time without a readable member before a reset; `0` waits forever |
| `flapWindow` | 2m | C6 window for a reconfig that changes no membership |
| `capacityRestore` | `reset-pod` | `reset-pod`, `reset-all` or `release` |
| `backstopInterval` | 10s | longest time a change can go unseen |

A key that is absent, unreadable or outside its allowed values uses its default, and a missing ConfigMap means
every default. The allowed values are a positive duration for every key except `verifyTimeout` and
`unseenTimeout`, which may be zero, and one of `reset-pod`, `reset-all` or `release` for `capacityRestore`.

The manager never stops acting on a group because of the policy. A value it cannot use falls back to the
default, and the manager logs the policy it loaded, counts the fallback and creates a `Warning` Event on the
ConfigMap, so a typo is visible without halting recovery.

The manager reads the ConfigMap and does not create it. It is not part of the EngineGroup spec, so editing it
changes no generation a user owns, and the manager watches it to reload every session. There is no per-group
override: a group that needs different waits needs its own namespace.

## Controller architecture

```text
manager
  cache: EngineGroup, target, target Pod and fault Event objects in the managed namespace
  triggers: watch sources from the workload plugin, one queue for EngineGroup keys
  sessions: map[namespaced name]*session
    session
      engine plugin
      workload plugin
      journal
      controller (phases, deadlines, checks, actions)
      last status snapshot
```

The manager uses the existing per-group controller. The reconciler owns object lifecycle, plugin construction,
status projection and triggers. The per-group controller still owns phases, deadlines, the journal, checks and
actions.

The manager's cache is restricted to `--namespace`, and holds the EngineGroups, their targets, the target Pods
and the fault Events of that namespace. Pods are selected by the target's name label and Events by reason. The
workload and journal use the API reader and writer directly, as they do in the current implementation.

| Piece | Responsibility |
|---|---|
| `EngineGroupReconciler` | watches the EngineGroups, their targets, their target Pods and their fault Events, validates specs, resolves the workload and engine plugins, starts and stops sessions, runs one step per reconcile, schedules the next wait, writes status |
| `session` | holds the engine, workload, journal, `Config` and `Controller` for one EngineGroup |
| `enginefault.Controller` | the existing `Step` state machine |
| plugin factories | build an engine or workload from manager-wide options |
| `journal.Journal` | the durable `Record` for one group |
| status projector | maps a controller snapshot to `EngineGroupStatus` |

### Sessions

A session is created on the first reconcile for an EngineGroup and kept in memory between steps. It holds the loaded
journal version and the in-memory state that must survive between steps, such as the deadline restart after a
leader change.

| Event | Session action |
|---|---|
| EngineGroup created | create a session; load the journal |
| EngineGroup generation changed | stop the old session; create a new one; load the same journal |
| Policy ConfigMap changed | stop every session; create each one again with the new policy and the same journal |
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
| `--ft-*` timeouts | removed; the waits are in the policy ConfigMap |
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
The owner reference is the target workload. The version remains `<resourceVersion>/<digest>`. The record gains
the plan fingerprint and the time it was first seen; a record written by the old deployment has neither, and
the first observation after take-over starts the confirm window. A group moved from the old deployment is
adopted.

### Telemetry

Telemetry becomes per group.

- A recorder is created with a group identity, and every log line, metric and Event carries it.
- The `group` metric label is `<namespace>/<name>`.
- Every step records its trigger, `event`, `deadline` or `backstop`, and the time from the trigger to the step.
- Kubernetes Events are emitted on the EngineGroup, so `kubectl describe eg` shows the incident series for the group.
- Incident history stays in `ConfigMap/<name>-ft-incidents`, owned by the target.
- Manager readiness becomes: the cache is synced, and every active session has completed a step within a stale
  threshold derived from its timeouts. With no EngineGroups the manager is ready. An invalid EngineGroup does not
  affect manager readiness; its `Accepted` condition reports the problem.

Status is a current projection written only by the leader. Events, metrics and incident history are best-effort
history.

## Triggers

The manager reads a group when something happened to it, and also on a timer so that a missed event only delays
a step.

| Trigger | Source | Arrives |
|---|---|---|
| Event | the cache: an EngineGroup, its target, a target Pod, a fault Event | when the object changes |
| Deadline | the session's record, through `Session.Next` | when a wait the controller is in runs out |
| Backstop | `backstopInterval` in the [policy](#recovery-policy) | when nothing else ran for the group |

A trigger decides when a step runs. It never decides what the step does: `Step` re-reads the group with
`Discover` and `Observe`, and the policy plans on that read. The trigger carries no observation.

### Sources

The reconciler watches one object kind per source, and each source maps an object to the EngineGroup keys it
belongs to. Sources come from the workload plugin, so the controller names no kind, label or Event reason.

```go
// internal/workload
type Source struct {
    Object    client.Object
    Selector  labels.Selector
    Predicate predicate.Predicate
    Groups    func(client.Object) []types.NamespacedName
}
```

`lws` returns four sources:

| Object | Predicate | Key |
|---|---|---|
| `EngineGroup` | create, delete, `generation` change | itself |
| Target (`LeaderWorkerSet`) | create, delete, update | itself, matched by name |
| `Pod` with the target's name label | deletion, phase change, Ready condition, engine container restart | the label's value |
| `Event` with reason `EngineFault` | create and update | the Event's `iro.llm-d.ai/group` label |

The manager registers one source of its own: the [policy ConfigMap](#recovery-policy), whose key is every
EngineGroup in the namespace.

The EngineGroup source is the primary watch and uses the same `Reconcile` as every other source. A status write
changes `resourceVersion` and leaves the generation alone, so it does not enqueue.

### The fault Event

An engine fault inside a running Pod produces no Kubernetes change: the engine process stays up and its health
endpoint keeps answering. The engine reports the fault in its own status API, which the manager reads through
the engine driver.

A reporter container beside the engine turns that report into an object the manager can watch. It reads the
engine's status on loopback, fingerprints it, and creates an Event in its own namespace:

```yaml
apiVersion: events.k8s.io/v1
kind: Event
reason: EngineFault
type: Warning
reportingComponent: iro-fault-reporter
involvedObject: {kind: Pod, name: llama-70b-0-3, uid: d1}
metadata:
  labels: {iro.llm-d.ai/group: llama-70b}
message: "dp3 dead fault_info=nccl timeout"
```

| Property | Value |
|---|---|
| Reads | the engine's status endpoint on loopback, for the ranks this Pod hosts |
| Fingerprint | rank, status, fault info, mask and fault-tolerance state, sorted |
| Publishes | on a fingerprint change, at most once per 5s, while it reports a fault or a state in flight |
| Silent | while every rank reads healthy |
| Never | patches its Pod, calls the manager or decides anything |

The Event carries the group name in a label, which is the only field the controller reads. The step that follows
re-reads the engine.

The report is an Event because the manager writes its own annotation on the same Pod for routing, with an
optimistic lock, so a second writer on that object conflicts with it. Creating an Event also needs one
permission that is not `pods/patch`.

The reporter is a container in the target's Pod, so `spec.engine` and the engine container list both become
required. The workload plugin hashes the named containers into `Pod.Identity`, and an empty list means every
container counts, including the reporter: a reporter restart would then read as lost members.

### Queueing

The reconciler runs with `MaxConcurrentReconciles` greater than one, so two EngineGroups can step at the same
time. controller-runtime serializes reconciles for one key, so a group never steps twice at once.

Repeated triggers for one key collapse: `Add` on a key already waiting does nothing, and a key being processed
is queued once more when the step returns. A session also refuses a step sooner than a fixed minimum after the
previous one and leaves the key queued, so a batch of Events, such as the Pod deletions of a `ResetAll`, costs
one step.

### Acting on one observation

The controller sends a reconfig only after the same plan has held for `confirmWindow`, measured
from the first observation of that plan. The session keeps the plan fingerprint and its first-seen time in the
record, so a new leader continues the wait.

This replaces a gate the per-group `Step` derived from the read interval, which was two reads of the same plan.
Reads now arrive at arbitrary times, so the gate is a duration.

### Durations

Each key in the [recovery policy](#recovery-policy) bounds a wait the controller is in. None sets how often a
group is read.

`confirmWindow` and `flapWindow` guard different things. `confirmWindow` runs from the first observation of one
plan, before the controller acts. `flapWindow` runs across incidents, after a reconfig that changed no
membership.

Two settings are gone:

| Setting | Why |
|---|---|
| `spec.recovery.pollInterval` | it set the read cadence. `confirmWindow` bounds acting on one observation, and `backstopInterval` bounds how long a change can go unseen. |
| `--ft-status-interval` | it set the refresh rate of status timestamps. The writer refreshes them at a fixed 10s. |

A reconfig in flight and a failed `Verify` are waits, and the session schedules them from the deadline that
bounds each one. `Session.Next` returns the shortest of the remaining `confirmWindow`, the remaining
`applyTimeout` or `verifyTimeout` of a wait in progress, and the backstop. No event is needed to leave a wait.

### Missed triggers

A trigger can be lost: the manager may not hold the lease, the cache may not be synced, the reporter may be
missing, or the API server may refuse an Event. None of these loses the fault, because the backstop reads every
group.

| Gap | Recovered by |
|---|---|
| no leader | the initial list on gaining the lease enqueues every EngineGroup |
| cache not synced | the initial list |
| no reporter in the Pod | the backstop |
| Event dropped or not yet readable | the backstop |

## Reconcile loop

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
        return ctrl.Result{RequeueAfter: r.policy.BackstopInterval}, nil
    }

    session, err := r.sessions.GetOrCreate(ctx, &eg, resolved)
    if err != nil {
        r.writeStatus(ctx, &eg, invalid(err))
        return ctrl.Result{RequeueAfter: r.policy.BackstopInterval}, nil
    }

    stepCtx, cancel := context.WithTimeout(ctx, session.Config.ApplyTimeout)
    stepErr := session.Controller.Step(stepCtx)
    cancel()

    if errors.Is(stepErr, journal.ErrConflict) {
        r.sessions.Stop(req.NamespacedName)
        return ctrl.Result{RequeueAfter: r.policy.BackstopInterval}, nil
    }
    if stepErr != nil {
        ctrl.LoggerFrom(ctx).Error(stepErr, "step failed", "group", session.ID)
    }

    r.writeStatus(ctx, &eg, session.Snapshot())
    return ctrl.Result{RequeueAfter: session.Next()}, nil
}
```

`writeStatus` logs its own failure and returns no error. `GetOrCreate` compares the stored EngineGroup UID and
generation; a mismatch stops the old session and creates a new one with the same journal. A failed `resolve`
has no session to schedule a wait, so it is retried on the backstop. A target that appears later enqueues
through its own source.

`resolve` performs these checks:

1. The workload and engine plugin names are registered.
2. The workload plugin can build and read the target with the EngineGroup's name in its namespace, and can
   resolve its engine container names.
3. The policy was loaded.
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
| 9 | project the record and the last step into status | all fields |

The per-group phases, deadlines, checks and actions are described in [the controller page](../components/controller.md).
This design changes who drives `Step` and where the status goes. `Step` keeps its `error` result; the controller
keeps the last plan and action in the session snapshot for the status projector. The journal does not store
them.

### Status writes

Status is written after the step, including when the step returned an error. The writer:

1. Builds the desired status from the session snapshot and the EngineGroup generation.
2. Compares it with the existing status, ignoring `observedAt`, `since` and condition `lastTransitionTime`.
3. Writes immediately when a phase, condition, plan, action, Pod or member changed.
4. Writes a refresh with only new timestamps at most once per 10s.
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
| spec invalid, target missing, engine container missing or engine layout unknown | `Accepted=False`; no session; retry on the backstop |
| policy ConfigMap holds a value it cannot use | that key uses its default; the manager logs it, counts it and creates an Event on the ConfigMap; the group keeps being acted on |
| plugin factory fails | `Accepted=False` with `InvalidSpec`; no session; retry on the backstop |
| `Step` returns a workload or engine error | the step has already saved and recorded what it attempted; log it; retry on the backstop |
| `Step` returns `journal.ErrConflict` | drop the session; load again on the next reconcile |
| status write fails | log it; recovery continues; retry on the next backstop step |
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
  verbs: ["get", "list", "watch"]
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch", "patch", "delete"]
- apiGroups: [""]
  resources: ["configmaps"]
  verbs: ["get", "list", "watch", "create", "update", "patch"]
- apiGroups: ["coordination.k8s.io"]
  resources: ["leases"]
  verbs: ["get", "create", "update"]
- apiGroups: ["", "events.k8s.io"]
  resources: ["events"]
  verbs: ["get", "list", "watch", "create", "patch"]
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
| `leaderworkersets` get, list, watch | the target source, and `Discover` reads the target spec |
| `pods` get, list, watch, patch, delete | the Pod source, `Discover`, `SetActivePorts`, `Reset` and `ResetAll` |
| `configmaps` get, list, watch, create, update, patch | the policy ConfigMap, the journal and incident history |
| `leases` get, create, update | leader election |
| `events` get, list, watch | the fault Events that wake the loop |
| `events` create, patch | incident and phase Events on the EngineGroup |

If the manager runs in a separate operator namespace, the Lease rule moves to a Role and RoleBinding in that
namespace. The Role in the managed namespace keeps the EngineGroup, workload, Pod, ConfigMap and Event rules,
and drops the Lease rule. Add the Event rule to the operator namespace Role if leader election emits Events
there.

The reporter runs in the target's Pod and needs no access to the group. It creates Events in its own namespace:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: llm-d-fault-reporter
  namespace: llm-d
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: llm-d-fault-reporter
  namespace: llm-d
rules:
- apiGroups: ["", "events.k8s.io"]
  resources: ["events"]
  verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: llm-d-fault-reporter
  namespace: llm-d
subjects:
- kind: ServiceAccount
  name: llm-d-fault-reporter
  namespace: llm-d
roleRef:
  kind: Role
  name: llm-d-fault-reporter
  apiGroup: rbac.authorization.k8s.io
```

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
kubectl apply -f deploy/kubernetes/config.yaml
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
        - --ft-config=iro-ft-config
```

`--namespace` defaults to the value of `POD_NAMESPACE` from the downward API. `--leader-election-namespace`
defaults to the same value. The example sets both explicitly. A manifest that relies on the defaults adds a
`POD_NAMESPACE` environment variable from `metadata.namespace`.

| Manager flag | Default | Meaning |
|---|---|---|
| `--namespace` | `POD_NAMESPACE` | the one namespace the manager watches |
| `--leader-election-namespace` | `POD_NAMESPACE` | the namespace of the leader-election Lease |
| `--ft-config` | `iro-ft-config` | the ConfigMap that holds the waits |
| `--ft-dry-run` | false | decide as usual, but only log what recovery would do |
| `--enable-engine-ft` | false | turns the controller on |

The reporter container, its ServiceAccount and the engine container list belong to the target's Pod template.
See [the fault Event](#the-fault-event).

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
| A trigger is not an action | an event only decides when a step runs; `Step` re-reads the group and the policy plans on that read |
| Acting needs a confirmed plan | a reconfig needs the same plan held for `confirmWindow` |
| A missing trigger changes latency only | the backstop reads every group, so a lost Event, an absent reporter or a leader gap cannot hide a fault |
| A policy is one object per namespace | every group reads the same ConfigMap; a value that cannot be used falls back to its default, so a policy edit cannot stop recovery |
| The reporter cannot act on the group | it creates Events in its namespace and holds no Pod, ConfigMap or EngineGroup permission |

## Migration

The old and new managers can write the same journal. Stop the old manager before starting the new one. Two
managers with different Lease names would both act on the same group.

1. Install the CRD, the Role and the policy ConfigMap.
2. Scale the per-group Deployment to zero. Its Lease is released.
3. Create one EngineGroup per LWS, with `metadata.name` equal to the old `--lws-name`, `spec.workload: lws` and
   `spec.engine: vllm`. The engine plugin infers ranks and ports from the Pods. `--lws-engine-containers` becomes
   a manager-wide workload flag; `--vllm-ranks-per-pod` and `--vllm-api-port` are removed; `--vllm-store-port`
   stays engine-wide when the store port is not inferred. The old `--ft-*` values become the policy ConfigMap.
4. Add the reporter container and its ServiceAccount to each target's Pod template, and name the engine
   containers in the target's `llm-d.ai/engine-containers` annotation. See [the fault Event](#the-fault-event).
5. Deploy the new manager in the namespace.
6. Check that each EngineGroup reaches `Accepted=True` and that the phase matches the old journal. The manager
   adopts `ConfigMap/<name>-ft-state` as it is.
7. Remove the old per-group Deployments, ServiceAccounts, Roles and RoleBindings.

For rollback, scale the new manager to zero and restore the old Deployment. The record keeps its format and
gains the confirm fields, which the old manager ignores. The old manager ignores the EngineGroups.

The e2e manifests change in the same way: one manager for the namespace, one EngineGroup per LWS with the LWS
name, and one Role that includes the EngineGroup rules.

## Implementation plan

| Step | Files | Result |
|---|---|---|
| 1. API and CRD | `api/v1alpha1/`, generated deepcopy, `deploy/kubernetes/crd.yaml` and `config.yaml`, Makefile `generate` and `manifests` targets | the object and the policy can be applied and inspected |
| 2. Reconciler and sessions | `internal/controller/enginefault/reconciler.go`, `session.go`, `setup.go`, `cmd/main.go` | one manager runs many EngineGroups |
| 3. Triggers | `workload.Source` and `Workload.Sources`, the LWS sources, `Watches` in the reconciler, `confirmWindow` in the record | a Pod change or a fault Event starts a step |
| 4. Fault reporter | `cmd/fault-reporter/`, the engine reporter, the reporter ServiceAccount and Role, the e2e Pod template | an engine fault reaches the manager as an Event |
| 5. Plugin selection and inference | engine and workload factory interfaces, `workload.Pod.EngineContainers`, LWS and vLLM layout inference | the EngineGroup spec has no plugin parameters |
| 6. Status projection | snapshot types in `enginefault`, status writer in the reconciler, `internal/telemetry` per-group recorder | `kubectl get eg` and `describe` show health |
| 7. Deployment and e2e | `deploy/kubernetes/`, `hack/e2e/` | the reference deployment uses one manager per namespace |
| 8. Docs | controller, journal, telemetry, workloads and getting-started pages | the published docs describe the deployed behavior |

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
- a Pod deletion and an `EngineFault` Event each start a step while the backstop is at 60s
- twelve Pod deletions during a `ResetAll` run one step
- a reconfig waits for `confirmWindow` and is not sent on one observation
- a fault recovers with the reporter removed, with the same outcome, on the backstop
- the reporter's ServiceAccount creates Events and cannot read Pods or write ConfigMaps
- a policy ConfigMap change reloads every session without a restart and keeps each phase
- an invalid policy value uses that key's default and the group keeps being acted on
- a change of `confirmWindow` in the ConfigMap takes effect on the next step

## Appendix: status at each timeline step

[The recovery timeline](../figures/recovery-timeline.svg) shows one member dying and coming back, as the Pods and
members that the workload and the engine report. This appendix gives the `status` the manager writes after the
step that produces each row.

The rows assume four Pods with one rank each, an engine that can grow, `capacityRestore: reset-pod`, and a
`confirmWindow` that has passed at every row that acts. The figure names members `m0`-`m3`; the status carries
the engine's own names, `dp0`-`dp3` for vLLM. Timestamps are illustrative. Where the figure folds several steps
into one row, the row shows the status after the last of them, and `Accepted` is `True` with `Valid` throughout.
`members` and `activePorts` are absent from the object when they are empty. Every row has its full status below.

| Row | `phase` | `Ready` | `Progressing` | `Degraded` | `status.plan` | `status.lastAction` | `status.incident` | `activePorts` |
|---|---|---|---|---|---|---|---|---|
| t0 | serving | True `Serving` | False `Idle` | False `Full` | `Healthy`, `none` | none | none | one per Pod, `[8000]`-`[8003]` |
| t1 | recovering | False `Recovering` | True `Recovering` | True `BelowFull` | `Change`, remove `dp3@identity-d1`, `proposed` | `Probe`, `Succeeded` | open, affected `dp3@identity-d1` | unchanged: an admitted member keeps its port while it cannot serve |
| t2 | serving | True `Serving` | False `Idle` | True `BelowFull` | `Change`, remove `dp3@identity-d1`, `succeeded` | `Verify`, `Succeeded` | none: `Verify` closed it with `Shrunk` | pod-3 `[]` |
| t3 | serving | True `Serving` | True `RestoringCapacity` | True `BelowFull` | `Healthy`, `none` | `Reset` `[pod-3]`, `Succeeded` | none | pod-3 `[]` |
| t4 | serving | True `Serving` | True `ReconfigInFlight` | True `BelowFull` | `Change`, add `dp3@identity-d2`, `sent` | `Apply` `iro-ft-9a04`, `InProgress` | none | pod-3 `[]` |
| t5 | serving | True `Serving` | False `Idle` | False `Full` | `Healthy`, `none` | `Verify`, `Succeeded` | none | one per Pod, `[8000]`-`[8003]` |

`status.reason` carries the policy's sentence for the plan it acted on, then the controller's own words for what it
did: `4 ranks healthy` at t0, `remove dead dp3@identity-d1 (dead)` at t1, `reconfig iro-ft-7c1e succeeded` until
the check runs and `verified` at t2, and `3 ranks healthy` at t3 and t4. At t3 the policy returns a `Healthy` plan
while the restore runs; the restore is an action, so it has no plan and shows only in `status.lastAction`.

The status has no field for "this Pod is being reset". A reader sees it in `Progressing` with `RestoringCapacity`,
in `status.lastAction.kind: Reset`, and in a Pod with no admitted member and no active ports.

### t0: serving, nothing in flight

```yaml
status:
  observedGeneration: 1
  phase: serving
  reason: 4 ranks healthy
  since: "2026-12-14T09:58:00Z"
  conditions:
  - type: Accepted
    status: "True"
    reason: Valid
    message: spec accepted
    lastTransitionTime: "2026-12-14T09:55:00Z"
    observedGeneration: 1
  - type: Ready
    status: "True"
    reason: Serving
    message: 4 ranks healthy
    lastTransitionTime: "2026-12-14T09:58:00Z"
    observedGeneration: 1
  - type: Progressing
    status: "False"
    reason: Idle
    message: nothing in flight
    lastTransitionTime: "2026-12-14T09:58:00Z"
    observedGeneration: 1
  - type: Degraded
    status: "False"
    reason: Full
    message: 4 of 4 members admitted
    lastTransitionTime: "2026-12-14T09:58:00Z"
    observedGeneration: 1
  group:
    observedAt: "2026-12-14T10:00:00Z"
    seen: true
  pods:
  - name: pod-0
    uid: a1
    index: 0
    node: gpu-node-1
    state: Ready
    identity: identity-a1
    members: [dp0]
    activePorts: [8000]
  - name: pod-1
    uid: b1
    index: 1
    node: gpu-node-2
    state: Ready
    identity: identity-b1
    members: [dp1]
    activePorts: [8001]
  - name: pod-2
    uid: c1
    index: 2
    node: gpu-node-3
    state: Ready
    identity: identity-c1
    members: [dp2]
    activePorts: [8002]
  - name: pod-3
    uid: d1
    index: 3
    node: gpu-node-4
    state: Ready
    identity: identity-d1
    members: [dp3]
    activePorts: [8003]
  members:
  - id: dp0@identity-a1
    pod: pod-0
    port: 8000
    state: admitted
    serving: true
  - id: dp1@identity-b1
    pod: pod-1
    port: 8001
    state: admitted
    serving: true
  - id: dp2@identity-c1
    pod: pod-2
    port: 8002
    state: admitted
    serving: true
  - id: dp3@identity-d1
    pod: pod-3
    port: 8003
    state: admitted
    serving: true
  plan:
    kind: Healthy
    reason: 4 ranks healthy
    disposition: none
    observedAt: "2026-12-14T10:00:00Z"
```

### t1: the fault

```yaml
status:
  observedGeneration: 1
  phase: recovering
  reason: remove dead dp3@identity-d1 (dead)
  since: "2026-12-14T10:00:01Z"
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
    message: dp3@identity-d1 is dead
    lastTransitionTime: "2026-12-14T10:00:01Z"
    observedGeneration: 1
  - type: Progressing
    status: "True"
    reason: Recovering
    message: plan proposed, not sent
    lastTransitionTime: "2026-12-14T10:00:01Z"
    observedGeneration: 1
  - type: Degraded
    status: "True"
    reason: BelowFull
    message: dp3@identity-d1 is terminal
    lastTransitionTime: "2026-12-14T10:00:01Z"
    observedGeneration: 1
  group:
    observedAt: "2026-12-14T10:00:01Z"
    seen: true
  pods:
  - name: pod-0
    uid: a1
    index: 0
    node: gpu-node-1
    state: Ready
    identity: identity-a1
    members: [dp0]
    activePorts: [8000]
  - name: pod-1
    uid: b1
    index: 1
    node: gpu-node-2
    state: Ready
    identity: identity-b1
    members: [dp1]
    activePorts: [8001]
  - name: pod-2
    uid: c1
    index: 2
    node: gpu-node-3
    state: Ready
    identity: identity-c1
    members: [dp2]
    activePorts: [8002]
  - name: pod-3
    uid: d1
    index: 3
    node: gpu-node-4
    state: Ready
    identity: identity-d1
    members: [dp3]
    activePorts: [8003]
  members:
  - id: dp0@identity-a1
    pod: pod-0
    port: 8000
    state: admitted
    detail: 'unhealthy: nccl timeout mask=[3]'
  - id: dp1@identity-b1
    pod: pod-1
    port: 8001
    state: admitted
    detail: 'unhealthy: nccl timeout mask=[3]'
  - id: dp2@identity-c1
    pod: pod-2
    port: 8002
    state: admitted
    detail: 'unhealthy: nccl timeout mask=[3]'
  - id: dp3@identity-d1
    pod: pod-3
    port: 8003
    state: admitted
    terminal: true
    detail: dead
  plan:
    kind: Change
    reason: remove dead dp3@identity-d1 (dead)
    participants: [dp0@identity-a1, dp1@identity-b1, dp2@identity-c1]
    remove: [dp3@identity-d1]
    disposition: proposed
    observedAt: "2026-12-14T10:00:01Z"
  lastAction:
    kind: Probe
    startedAt: "2026-12-14T10:00:01Z"
    finishedAt: "2026-12-14T10:00:02Z"
    result: Succeeded
    message: no member served a completion; 3 paused
  incident:
    id: inc-7c1e
    opened: "2026-12-14T10:00:01Z"
    cause: remove dead dp3@identity-d1 (dead)
    affected: [dp3@identity-d1]
    pods: [pod-3]
    nodes: [gpu-node-4]
```

The Pod holding the dead member is `Ready`: its container runs and the workload reports what it sees. The member
is the part that is `terminal`, and the Pod keeps its port because the member is still admitted.

### t2: the shrink

```yaml
status:
  observedGeneration: 1
  phase: serving
  reason: verified
  since: "2026-12-14T10:00:04Z"
  conditions:
  - type: Accepted
    status: "True"
    reason: Valid
    message: spec accepted
    lastTransitionTime: "2026-12-14T09:55:00Z"
    observedGeneration: 1
  - type: Ready
    status: "True"
    reason: Serving
    message: 3 ranks healthy
    lastTransitionTime: "2026-12-14T10:00:04Z"
    observedGeneration: 1
  - type: Progressing
    status: "False"
    reason: Idle
    message: nothing in flight
    lastTransitionTime: "2026-12-14T10:00:05Z"
    observedGeneration: 1
  - type: Degraded
    status: "True"
    reason: BelowFull
    message: dp3@identity-d1 is excluded
    lastTransitionTime: "2026-12-14T10:00:04Z"
    observedGeneration: 1
  group:
    observedAt: "2026-12-14T10:00:05Z"
    seen: true
  pods:
  - name: pod-0
    uid: a1
    index: 0
    node: gpu-node-1
    state: Ready
    identity: identity-a1
    members: [dp0]
    activePorts: [8000]
  - name: pod-1
    uid: b1
    index: 1
    node: gpu-node-2
    state: Ready
    identity: identity-b1
    members: [dp1]
    activePorts: [8001]
  - name: pod-2
    uid: c1
    index: 2
    node: gpu-node-3
    state: Ready
    identity: identity-c1
    members: [dp2]
    activePorts: [8002]
  - name: pod-3
    uid: d1
    index: 3
    node: gpu-node-4
    state: Ready
    identity: identity-d1
    members: [dp3]
  members:
  - id: dp0@identity-a1
    pod: pod-0
    port: 8000
    state: admitted
    serving: true
  - id: dp1@identity-b1
    pod: pod-1
    port: 8001
    state: admitted
    serving: true
  - id: dp2@identity-c1
    pod: pod-2
    port: 8002
    state: admitted
    serving: true
  - id: dp3@identity-d1
    pod: pod-3
    port: 8003
    state: excluded
    terminal: true
    detail: dead
  plan:
    kind: Change
    reason: remove dead dp3@identity-d1 (dead)
    participants: [dp0@identity-a1, dp1@identity-b1, dp2@identity-c1]
    remove: [dp3@identity-d1]
    disposition: succeeded
    observedAt: "2026-12-14T10:00:03Z"
  lastAction:
    kind: Verify
    startedAt: "2026-12-14T10:00:05Z"
    finishedAt: "2026-12-14T10:00:05Z"
    result: Succeeded
    message: 3 members generated 8 tokens
```

There is no `status.incident`: `Verify` closed it with outcome `Shrunk`. The plan stays `succeeded` until the
policy returns another one. pod-3 is still there and still `Ready`, with nowhere to route because its only member
is excluded.

### t3: capacity restore in flight

The excluded member is gone with its Pod, so `status.members` lists three. The replacement Pod has no member
until the engine reports one.

```yaml
status:
  observedGeneration: 1
  phase: serving
  reason: 3 ranks healthy
  since: "2026-12-14T10:00:04Z"
  conditions:
  - type: Accepted
    status: "True"
    reason: Valid
    message: spec accepted
    lastTransitionTime: "2026-12-14T09:55:00Z"
    observedGeneration: 1
  - type: Ready
    status: "True"
    reason: Serving
    message: 3 ranks healthy
    lastTransitionTime: "2026-12-14T10:00:04Z"
    observedGeneration: 1
  - type: Progressing
    status: "True"
    reason: RestoringCapacity
    message: reset-pod requested for pod-3
    lastTransitionTime: "2026-12-14T10:00:06Z"
    observedGeneration: 1
  - type: Degraded
    status: "True"
    reason: BelowFull
    message: 3 of 4 members admitted
    lastTransitionTime: "2026-12-14T10:00:04Z"
    observedGeneration: 1
  group:
    observedAt: "2026-12-14T10:00:12Z"
    seen: true
  pods:
  - name: pod-0
    uid: a1
    index: 0
    node: gpu-node-1
    state: Ready
    identity: identity-a1
    members: [dp0]
    activePorts: [8000]
  - name: pod-1
    uid: b1
    index: 1
    node: gpu-node-2
    state: Ready
    identity: identity-b1
    members: [dp1]
    activePorts: [8001]
  - name: pod-2
    uid: c1
    index: 2
    node: gpu-node-3
    state: Ready
    identity: identity-c1
    members: [dp2]
    activePorts: [8002]
  - name: pod-3
    uid: d2
    index: 3
    node: gpu-node-4
    state: Starting
    identity: identity-d2
  members:
  - id: dp0@identity-a1
    pod: pod-0
    port: 8000
    state: admitted
    serving: true
  - id: dp1@identity-b1
    pod: pod-1
    port: 8001
    state: admitted
    serving: true
  - id: dp2@identity-c1
    pod: pod-2
    port: 8002
    state: admitted
    serving: true
  plan:
    kind: Healthy
    reason: 3 ranks healthy
    disposition: none
    observedAt: "2026-12-14T10:00:12Z"
  lastAction:
    kind: Reset
    pods: [pod-3]
    startedAt: "2026-12-14T10:00:06Z"
    finishedAt: "2026-12-14T10:00:07Z"
    result: Succeeded
    message: pod-3 deleted
```

### t4: the grow

```yaml
status:
  observedGeneration: 1
  phase: serving
  reason: 3 ranks healthy
  since: "2026-12-14T10:00:04Z"
  conditions:
  - type: Accepted
    status: "True"
    reason: Valid
    message: spec accepted
    lastTransitionTime: "2026-12-14T09:55:00Z"
    observedGeneration: 1
  - type: Ready
    status: "True"
    reason: Serving
    message: 3 ranks healthy
    lastTransitionTime: "2026-12-14T10:00:04Z"
    observedGeneration: 1
  - type: Progressing
    status: "True"
    reason: ReconfigInFlight
    message: reconfig iro-ft-9a04 is in flight
    lastTransitionTime: "2026-12-14T10:00:41Z"
    observedGeneration: 1
  - type: Degraded
    status: "True"
    reason: BelowFull
    message: pod-3 has no admitted member
    lastTransitionTime: "2026-12-14T10:00:04Z"
    observedGeneration: 1
  group:
    observedAt: "2026-12-14T10:00:41Z"
    seen: true
  pods:
  - name: pod-0
    uid: a1
    index: 0
    node: gpu-node-1
    state: Ready
    identity: identity-a1
    members: [dp0]
    activePorts: [8000]
  - name: pod-1
    uid: b1
    index: 1
    node: gpu-node-2
    state: Ready
    identity: identity-b1
    members: [dp1]
    activePorts: [8001]
  - name: pod-2
    uid: c1
    index: 2
    node: gpu-node-3
    state: Ready
    identity: identity-c1
    members: [dp2]
    activePorts: [8002]
  - name: pod-3
    uid: d2
    index: 3
    node: gpu-node-4
    state: Ready
    identity: identity-d2
    members: [dp3]
  members:
  - id: dp0@identity-a1
    pod: pod-0
    port: 8000
    state: admitted
    serving: true
  - id: dp1@identity-b1
    pod: pod-1
    port: 8001
    state: admitted
    serving: true
  - id: dp2@identity-c1
    pod: pod-2
    port: 8002
    state: admitted
    serving: true
  - id: dp3@identity-d2
    pod: pod-3
    port: 8003
    state: candidate
    joinable: true
    detail: healthy
  plan:
    kind: Change
    reason: add dp3@identity-d2 (healthy)
    participants: [dp0@identity-a1, dp1@identity-b1, dp2@identity-c1]
    add: [dp3@identity-d2]
    disposition: sent
    observedAt: "2026-12-14T10:00:41Z"
  lastAction:
    kind: Apply
    reconfigID: iro-ft-9a04
    startedAt: "2026-12-14T10:00:41Z"
    result: InProgress
    message: 3 of 3 participants accepted
```

The new member is a `candidate`: it reads healthy and its Pod is `Ready`, and it serves traffic only once the
reconfig admits it. Until then its Pod has no port.

### t5: full again

```yaml
status:
  observedGeneration: 1
  phase: serving
  reason: 4 ranks healthy
  since: "2026-12-14T10:00:04Z"
  conditions:
  - type: Accepted
    status: "True"
    reason: Valid
    message: spec accepted
    lastTransitionTime: "2026-12-14T09:55:00Z"
    observedGeneration: 1
  - type: Ready
    status: "True"
    reason: Serving
    message: 4 ranks healthy
    lastTransitionTime: "2026-12-14T10:00:04Z"
    observedGeneration: 1
  - type: Progressing
    status: "False"
    reason: Idle
    message: nothing in flight
    lastTransitionTime: "2026-12-14T10:00:52Z"
    observedGeneration: 1
  - type: Degraded
    status: "False"
    reason: Full
    message: 4 of 4 members admitted
    lastTransitionTime: "2026-12-14T10:00:52Z"
    observedGeneration: 1
  group:
    observedAt: "2026-12-14T10:00:52Z"
    seen: true
  pods:
  - name: pod-0
    uid: a1
    index: 0
    node: gpu-node-1
    state: Ready
    identity: identity-a1
    members: [dp0]
    activePorts: [8000]
  - name: pod-1
    uid: b1
    index: 1
    node: gpu-node-2
    state: Ready
    identity: identity-b1
    members: [dp1]
    activePorts: [8001]
  - name: pod-2
    uid: c1
    index: 2
    node: gpu-node-3
    state: Ready
    identity: identity-c1
    members: [dp2]
    activePorts: [8002]
  - name: pod-3
    uid: d2
    index: 3
    node: gpu-node-4
    state: Ready
    identity: identity-d2
    members: [dp3]
    activePorts: [8003]
  members:
  - id: dp0@identity-a1
    pod: pod-0
    port: 8000
    state: admitted
    serving: true
  - id: dp1@identity-b1
    pod: pod-1
    port: 8001
    state: admitted
    serving: true
  - id: dp2@identity-c1
    pod: pod-2
    port: 8002
    state: admitted
    serving: true
  - id: dp3@identity-d2
    pod: pod-3
    port: 8003
    state: admitted
    serving: true
  plan:
    kind: Healthy
    reason: 4 ranks healthy
    disposition: none
    observedAt: "2026-12-14T10:00:52Z"
  lastAction:
    kind: Verify
    startedAt: "2026-12-14T10:00:52Z"
    finishedAt: "2026-12-14T10:00:52Z"
    result: Succeeded
    message: 4 members generated 8 tokens
```

`status.since` still dates from the moment the group served again after the shrink: the phase never left `serving`
while capacity came back. The member's name stays `dp3` and its identity is the replacement Pod's.
