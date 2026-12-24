# EngineGroupSet controller

- **Status:** Draft
- **Date:** 2026-12-22

## Summary

The existing deployment runs one manager process per engine group. Each process takes the group's namespace and
name as flags, holds its own leader-election lease, polls one workload, and keeps its state in a ConfigMap
journal.

This design runs one namespaced manager per namespace. The manager reconciles `EngineGroupSet` objects. One
object enrolls one workload object, found by a label selector, and covers every replica it runs. The object's
status is the controller's state: phases, deadlines, plans, in-flight reconfigs and incidents are written there
and read back, and there is no other store. Faults reach the manager as internal events from a observer that is the only reader of the engine's own state, and
as watches on the target and its Pods. Adding a group is a new object; the manager
does not restart.

| Goal | Check |
|---|---|
| Many groups per manager | one Deployment and one lease manage N `EngineGroupSet` objects and every replica inside them |
| One object per target | one `EngineGroupSet` per workload object, selected by label, with one `status.groups` entry per replica |
| One policies ConfigMap | every deployment's waits live in one ConfigMap, one key each |
| One store | the object's status is the record, and no journal or second source of truth exists |
| Health is visible | `kubectl get egs` and `kubectl describe egs` show every replica's phase, plan and last action |
| Faults wake the loop | an internal event from the observer, or a watch on the target or a Pod, starts a reconcile |
| Bounded retries | a failed call is retried up to `maxAttempts` times with the same request ID; a read has no attempts, and blindness is never an action |
| Recovery decisions are unchanged | phases, checks C1-C8, one reconfig in flight, reconfigs and resets |

Non-goals for this version:

- watching `EngineGroupSet` objects in several namespaces from one manager
- several engine groups behind one target, such as a prefill group and a decode group
- an engine calling the manager over the network
- several target workload objects behind one set: a set selects exactly one
- history in the object: the status is the current state, and Events, metrics and logs are the history

## Terms

| Term | Meaning |
|---|---|
| Manager | the Deployment and its process |
| Managed namespace | the one namespace the manager watches |
| EngineGroupSet | the namespaced API object that selects the workload object by label and reports the state of every replica |
| Target | the workload object whose labels match the set's `spec.selector` |
| Deployment label | `llm-d.ai/deployment` and `llm-d.ai/role` on the target and its Pods, read together as `deepseek_v4_serving/decode` |
| Replica | one group inside the target, as the target numbers it |
| Group | the Pods and members one replica runs, with its own record, phase, plan and incident |
| Session | the in-memory per-set controller: engine, workload, policy and one group controller per replica |
| Status | the `EngineGroupSet` status: the record the controller reads back on every reconcile |
| Plan | the engine policy's answer for the current observation |
| Action | one engine or workload call the controller makes |
| Trigger | what makes the manager run a reconcile: an event, a deadline or the requeue |
| EngineObserver | the manager's component that reads every rank's state; the only reader of member state, and the source of the report |
| Report | the observation the observer makes of a set, held in the session and used by the reconcile instead of reading the engine |
| Internal event | a queue entry the observer raises for a set, with no Kubernetes object behind it |
| Requeue | the reconciler's own timer, which reads a set when no deadline was scheduled |
| Confirm window | how long one plan must hold before a reconfig is sent |
| Policies ConfigMap | the one ConfigMap in the namespace whose keys are the policies; `--ft-policies` names it |

## Deployment topology

The CRD is a cluster-scoped API definition. Every other object is namespaced. The reference deployment puts the
manager in the namespace it manages. That keeps the ServiceAccount, Role, RoleBinding and leader-election Lease
in one namespace.

| Object | Namespace | Made by |
|---|---|---|
| `CustomResourceDefinition/enginegroupsets.iro.llm-d.ai` | cluster | a cluster administrator, once per cluster |
| Namespace `llm-d` | | a cluster administrator |
| Deployment, ServiceAccount, Role, RoleBinding | `llm-d` | the installation |
| Lease | `llm-d` | the manager, through controller-runtime |
| `EngineGroupSet` | `llm-d` | the user or a chart, one per target |
| Target workload object | `llm-d` | the user or a chart, labelled with its deployment and role |
| Policies ConfigMap | `llm-d` | the installation or the user, one per namespace |
| Events | `llm-d` | the manager |

One manager serves one namespace. A second namespace needs a second Deployment, with its own ServiceAccount,
Role, RoleBinding and Lease. The CRD is installed once.

## The EngineGroupSet API

| | |
|---|---|
| Group | `iro.llm-d.ai` |
| Version | `v1alpha1` |
| Kind | `EngineGroupSet` |
| Plural | `enginegroupsets` |
| Short name | `egs` |
| Scope | Namespaced |
| Subresources | `status` |

An `EngineGroupSet` enrolls one workload object, matched by label. The status reports every replica the target
runs. The controller never creates an `EngineGroupSet` or the workload object. The user or a chart creates both.

### Spec

`metadata.name` names the object and nothing else. The target is the workload object whose labels match
`spec.selector`.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `spec.workload` | string | yes | registered workload plugin/type |
| `spec.engine` | string | yes | registered engine plugin/type |
| `spec.selector` | LabelSelector | yes | selects one workload object, and its Pods by the same labels |
| `spec.policy` | string | no | the key of this deployment's policy in the policies ConfigMap; absent uses `default` or the built-in defaults |

The workload plugin knows the target kind. The spec has no target name, kind, API version or namespace, and no
replica count: the replicas are the ones the target reports, and the target is in the object's namespace.

The selector matches two labels the deployment puts on the workload object and on its Pod template:

```yaml
metadata:
  labels:
    llm-d.ai/deployment: deepseek_v4_serving
    llm-d.ai/role: decode
```

A label value cannot hold a `/`, so a deployment and a role are two labels, read together as
`deepseek_v4_serving/decode`. The same pair names the other roles, such as `glm_5_3/prefill`. Name the object after
the pair, for example `dsv4-decode`, and give the object the same two labels: `kubectl get egs -l
llm-d.ai/deployment=deepseek_v4_serving` then lists every set of one deployment.

The selector must match exactly one workload object. A set that matches none reports `TargetNotFound`, and one
that matches several reports `AmbiguousTarget`; in both cases the controller makes no engine or workload call. Two
sets whose selectors match the same target both report `SelectorConflict` and neither acts on it.

`spec.workload` and `spec.engine` are plugin names. The controller reads `spec.workload`, `spec.engine`,
`spec.selector` and `spec.policy` from the spec. The engine plugin infers ranks, ports and layout from the Pods.
The workload plugin uses its manager-wide options for workload-specific behavior. The waits are in the
[recovery policy](#recovery-policy).

### Status

| Field | Type | Meaning |
|---|---|---|
| `status.observedGeneration` | integer | the generation this status was built from |
| `status.target` | object | the workload object the selector matched: its name, and a UID that a reader compares with the live object to see whether the target was replaced; absent while nothing matches |
| `status.observedReplicas` | integer | the replica count the target reports; 0 means nothing serves and nothing is wrong |
| `status.conditions` | list | `Accepted`, `Ready`, `Progressing`, `Degraded`, over every replica |
| `status.groups` | list | one entry per replica, keyed by the index the target uses |

A group entry is the record the controller reads back on the next reconcile, plus the fields people read:

| Field | Meaning |
|---|---|
| `index` | the replica number the target uses |
| `phase` | `starting`, `serving` or `recovering` |
| `reason` | the controller's reason for the phase |
| `since` | when the phase started |
| `unseenSince` | when the replica stopped being readable: the workload could not report it, or no admitted member could be read; absent while it can be read |
| `lastNoChangeReconfig` | when a reconfig that changed no membership ended, for the flap window |
| `pods` | one entry per Pod: its name, UID, identity, and whether it is being removed |
| `members` | one entry per member: its ID, its state, whether it is terminal, and the engine's detail |
| `plan` | the policy's plan, the membership it would change, what the controller did with it, and the request it sent |
| `lastAction` | the last engine or workload call, its attempts and its result |
| `incident` | the open incident, when there is one |

### The status is the record

The controller keeps no journal. The group record lives in `status.groups` and every reconcile reads it back from
there. Four rules follow.

| Rule | How it holds |
|---|---|
| The record is written before every action | a reconcile writes its replica's entry into the object as it is now, and acts only after the write succeeds |
| A write that conflicts is a second writer | a save reports a conflict when another writer changed this replica's entry since it was last read or written. The reconcile ends without acting, and the next reconcile reads the entry it did not write. Another replica's entry moving in the same object is not a conflict |
| One writer | only the leader writes status, and nothing else may: a manifest must not carry `status`, and a user or another controller that patches it reverts a recovery in progress |
| A missing entry starts over | a group with no entry is `starting`; a group that was serving is admitted again, never reset |

The status is not a hint and not a cache. `Reconcile` reads it as its record, and the fields people read are part of
the same write.

A group entry costs about 100 bytes per member, so a set of 64 replicas with 8 ranks each stays far below the
1.5 MB object limit. A larger group belongs in more than one workload object, and so in more than one set.

#### What the entry leaves out

Only what the next reconcile cannot re-read goes in. Everything the controller reads again on every reconcile stays out, and
so does anything another object already holds.

| Not in the entry | Where it is |
|---|---|
| a Pod's state, index and node | `Discover` reads them every reconcile; `kubectl get pods` shows them |
| a Pod's serving ports | the Pod's routing annotation, which the manager writes |
| the Pod-to-member mapping, member names and ports | derived from `members[].id` and `pods[].identity` |
| whether a member serves, is unreadable or can join | derived from its state and its `detail` |
| the Pods an action named | `pods[].removing` while it runs, and Events after it ends |
| the plan's fingerprint | `plan.kind` with its `participants`, `remove` and `add` |
| whether the last read worked | `unseenSince` is present only while the replica is unreadable, and `Ready` says `Unseen` |
| whether the target is recreating | the conditions, which say `WorkloadRecreating` or `RecreateStopped` |
| history | Events, metrics and logs |

Writing the record as status has two costs. The status shares the object with the spec, so a user's edit and a reconcile
can conflict: the reconcile ends and the next one reads the new spec. And a status write that fails stops recovery for
that set, because the record has to be durable before an action; a journal failure stopped it the same way.

### Types

```go
package v1alpha1

import (
    metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=egs,categories=llm-d
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EngineGroupSet struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`

    Spec   EngineGroupSetSpec   `json:"spec"`
    Status EngineGroupSetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type EngineGroupSetList struct {
    metav1.TypeMeta `json:",inline"`
    metav1.ListMeta `json:"metadata,omitempty"`
    Items           []EngineGroupSet `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="self.workload == oldSelf.workload",message="workload plugin is immutable"
// +kubebuilder:validation:XValidation:rule="self.engine == oldSelf.engine",message="engine plugin is immutable"
// +kubebuilder:validation:XValidation:rule="self.selector == oldSelf.selector",message="selector is immutable"
type EngineGroupSetSpec struct {
    Workload string                `json:"workload"`
    Engine   string                `json:"engine"`
    Selector metav1.LabelSelector  `json:"selector"`
    Policy   string                `json:"policy,omitempty"`
}

type EngineGroupSetStatus struct {
    ObservedGeneration int64              `json:"observedGeneration,omitempty"`
    Target             *TargetStatus      `json:"target,omitempty"`
    ObservedReplicas   int32              `json:"observedReplicas"`
    Conditions         []metav1.Condition `json:"conditions,omitempty"`
    Groups             []GroupStatus      `json:"groups,omitempty"`
}

type TargetStatus struct {
    Name string `json:"name"`
    UID  string `json:"uid"`
}

type GroupStatus struct {
    Index                int32           `json:"index"`
    Phase                string          `json:"phase"`
    Reason               string          `json:"reason,omitempty"`
    Since                *metav1.Time    `json:"since,omitempty"`
    UnseenSince          *metav1.Time    `json:"unseenSince,omitempty"`
    LastNoChangeReconfig *metav1.Time    `json:"lastNoChangeReconfig,omitempty"`
    Pods                 []PodStatus     `json:"pods,omitempty"`
    Members              []MemberStatus  `json:"members,omitempty"`
    Plan                 *PlanStatus     `json:"plan,omitempty"`
    LastAction           *ActionStatus   `json:"lastAction,omitempty"`
    Incident             *IncidentStatus `json:"incident,omitempty"`
}

type PodStatus struct {
    Name     string `json:"name"`
    UID      string `json:"uid"`
    Identity string `json:"identity"`
    Removing bool   `json:"removing,omitempty"`
}

type MemberStatus struct {
    ID       string `json:"id"`
    State    string `json:"state"`
    Terminal bool   `json:"terminal,omitempty"`
    Detail   string `json:"detail,omitempty"`
}

type AcceptanceStatus struct {
    Member   string `json:"member"`
    Accepted bool   `json:"accepted"`
    Error    string `json:"error,omitempty"`
}

type PlanStatus struct {
    Kind         string       `json:"kind"`
    Reason       string       `json:"reason,omitempty"`
    Participants []string     `json:"participants,omitempty"`
    Remove       []string     `json:"remove,omitempty"`
    Add          []string     `json:"add,omitempty"`
    FirstSeen    *metav1.Time `json:"firstSeen,omitempty"`
    Disposition  string       `json:"disposition,omitempty"`

    // Set when the plan is sent and cleared when the reconfig ends.
    ReconfigID        string             `json:"reconfigID,omitempty"`
    SentAt            *metav1.Time       `json:"sentAt,omitempty"`
    Acceptances       []AcceptanceStatus `json:"acceptances,omitempty"`
    Verifying         []string           `json:"verifying,omitempty"`
    VerifyFailedSince *metav1.Time       `json:"verifyFailedSince,omitempty"`
}

type ActionStatus struct {
    Kind       string       `json:"kind"`
    StartedAt  *metav1.Time `json:"startedAt,omitempty"`
    FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
    Attempts   int32        `json:"attempts,omitempty"`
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

A member ID is the engine's own name and the Pod's identity, `dp3@identity-d1`. The engine plugin reports that
name, and the controller does not interpret it. `pods[].name` is the Pod object's name, which the target reuses for
a replacement, and `pods[].identity` is the engine instance in that place, which a replacement never reuses; see
[the workload's Pod](../components/workloads/index.md#pods). That is why the members are keyed by identity: the
state of a dead member cannot attach to the engine that replaces it in the same slot.

`status.members[].state` uses `candidate`, `admitted`, `excluded` or `rejected`. `status.members[].detail` is the
engine's one-line account of a member that is not serving, so an admitted member with no `detail` is serving.
`status.pods[].removing` says the controller asked the workload to replace that Pod, and the entry stays until the
Pod is gone: a replacement Pod arrives with a new UID and its own entry.

A group entry belongs to a replica, not to a Pod. Its key is the index the target gives that replica, and the Pod
UIDs live inside it, so replacing the leader, or any other Pod of the replica, changes the UIDs and keeps the
record: a phase or a drain in progress stays with the replica it belongs to. Keying by Pod UID instead would make
every replica look new at each replacement and lose what the controller was doing there.

`plan` carries the request it became. `firstSeen` is a plan waiting out `confirmWindow`; `reconfigID` is set when
`Apply` is called and cleared when the reconfig ends, and its presence is what "one reconfig in flight" means; the
acceptances, the members being verified and `verifyFailedSince` follow the request. The policy does not re-plan
while `reconfigID` is set, so the membership is stated once.

`reconfigID` is the request ID sent with `Apply`. The engine echoes it in its own status, and that is how
`Progress` tells the controller's request from another one, or from a fault that arrived after the reconfig ended.
The ID belongs to the reconfig and not to the attempt, so a retry sends the same one.

`status.plan.disposition` says what the controller did with the plan:

| Disposition | Meaning |
|---|---|
| `proposed` | the policy returned the plan; the controller has not sent it |
| `waiting` | the plan is `Wait`; the controller is running a deadline |
| `sent` | the plan became a reconfig and `Apply` was called |
| `succeeded` | the reconfig succeeded; a `Verify` may follow |
| `failed` | the reconfig failed, or `Apply` ran out of attempts |
| `dropped` | the controller did not send the plan, for example because a participant is unreadable |
| `none` | the plan is `Healthy` |

`status.lastAction.kind` is one of `Probe`, `Apply`, `Verify`, `SetActivePorts`, `Reset`, `ResetAll` or
`Release`. `status.lastAction.result` is one of `InProgress`, `Retrying`, `Succeeded`, `Failed`, `Unsupported` or
`Unknown`. `status.lastAction.attempts` counts the attempts of that action, including the first.

Conditions cover the whole set:

| Condition | True when | Reasons |
|---|---|---|
| `Accepted` | the spec is valid, the plugins are registered, the selector matches one workload object that no other set selects, and the engine plugin can infer a layout | `Valid`, `InvalidSpec`, `UnsupportedPlugin`, `TargetNotFound`, `AmbiguousTarget`, `SelectorConflict`, `EngineContainerNotFound`, `EngineLayoutUnknown` |
| `Ready` | every replica is `serving` and was readable in the last poll | `Serving`; false with `Starting`, `Recovering`, `Unseen`, `WorkloadRecreating`, `RecreateStopped`, `Empty` |
| `Progressing` | some replica has a deadline or an action in flight | `Starting`, `Recovering`, `ReconfigInFlight`, `Verifying`, `RestoringCapacity`; false with `Idle` |
| `Degraded` | some replica serves below full, is unseen, or has a target that stopped recreating it | `BelowFull`, `Unseen`, `RecreateStopped`; false with `Full`, and with `Empty` when the target reports no replicas |

The target can also report no replicas, as a role scaler or an autoscaler takes a role to zero. Then
`observedReplicas` is 0, `status.groups` is empty, and nothing serves and nothing is wrong: `Ready` and `Degraded`
are both false with `Empty`, `Progressing` is false with `Idle`, and the manager acts on nothing until a replica
appears.

### Example

The status below is what the manager writes after a fault in replica 0 of a two-replica set. The set and its target
have different names: the object is named after the deployment and role, and the selector finds the target. A
second replica adds a second `status.groups` entry with `index: 1`, and it is omitted here.

```yaml
apiVersion: iro.llm-d.ai/v1alpha1
kind: EngineGroupSet
metadata:
  name: dsv4-decode
  namespace: llm-d
  uid: 1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d
  generation: 1
  labels:
    llm-d.ai/deployment: deepseek_v4_serving
    llm-d.ai/role: decode
  creationTimestamp: "2026-12-14T09:55:00Z"
spec:
  workload: lws
  engine: vllm
  policy: dsv4-decode
  selector:
    matchLabels:
      llm-d.ai/deployment: deepseek_v4_serving
      llm-d.ai/role: decode
status:
  observedGeneration: 1
  target:
    name: dsv4-decode
    uid: 7f3a2c10-9d4e-4b21-8a55-2c6d9e0f1b3a
  observedReplicas: 2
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
    message: replica 0 is recovering
    lastTransitionTime: "2026-12-14T10:00:05Z"
    observedGeneration: 1
  - type: Progressing
    status: "True"
    reason: ReconfigInFlight
    message: replica 0 runs reconfig iro-ft-7c1e
    lastTransitionTime: "2026-12-14T10:00:08Z"
    observedGeneration: 1
  - type: Degraded
    status: "True"
    reason: BelowFull
    message: replica 0 serves 3 of 4 members
    lastTransitionTime: "2026-12-14T10:00:05Z"
    observedGeneration: 1
  groups:
  - index: 0
    phase: recovering
    reason: dp3 is dead; survivors paused
    since: "2026-12-14T10:00:05Z"
    pods:
    - {name: llama-70b-0, uid: a1, identity: identity-a1}
    - {name: llama-70b-0-1, uid: b1, identity: identity-b1}
    - {name: llama-70b-0-2, uid: c1, identity: identity-c1}
    - {name: llama-70b-0-3, uid: d1, identity: identity-d1}
    members:
    - {id: dp0@identity-a1, state: admitted, detail: 'unhealthy: nccl timeout mask=[3]'}
    - {id: dp1@identity-b1, state: admitted, detail: 'unhealthy: nccl timeout mask=[3]'}
    - {id: dp2@identity-c1, state: admitted, detail: 'unhealthy: nccl timeout mask=[3]'}
    - {id: dp3@identity-d1, state: admitted, terminal: true, detail: dead}
    plan:
      kind: Change
      reason: dp3 is dead; survivors paused
      participants: [dp0@identity-a1, dp1@identity-b1, dp2@identity-c1]
      remove: [dp3@identity-d1]
      disposition: sent
      firstSeen: "2026-12-14T10:00:05Z"
      reconfigID: iro-ft-7c1e
      sentAt: "2026-12-14T10:00:08Z"
    lastAction:
      kind: Apply
      startedAt: "2026-12-14T10:00:08Z"
      attempts: 1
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

```text
$ kubectl get egs -n llm-d
NAME         READY   AGE
dsv4-decode  False   12m
```

The columns are the set's `Ready` condition and its age. `kubectl get egs -o wide` and `kubectl describe egs`
show every replica's phase, plan and last action.

### Validation

- `metadata.name` names the object. It must be a DNS label.
- `spec.workload` and `spec.engine` are required. An unknown plugin name sets `Accepted=False` with
  `UnsupportedPlugin`.
- `spec.selector` is required and must match exactly one workload object in the object's namespace. No match sets
  `Accepted=False` with `TargetNotFound`, and several set it with `AmbiguousTarget`.
- Another set whose selector matches the same target sets `Accepted=False` with `SelectorConflict` on both, and
  neither acts.
- `spec.workload`, `spec.engine` and `spec.selector` are immutable. A different workload, engine or target needs a
  new `EngineGroupSet`, which prevents a reconcile that started on one target from finishing against another after a
  spec edit.
- `spec.policy` names a key in the [policies ConfigMap](#recovery-policy). A set with no `spec.policy`, or one
  whose key is not there, uses the `default` key when it exists and the built-in defaults otherwise, and the
  manager reports it with an Event.
- The engine plugin infers the member layout from the Pods. If it cannot, the object sets `Accepted=False` with
  `EngineLayoutUnknown` and the controller makes no engine or workload call.
- The workload plugin resolves the engine container names from the target annotation, the workload flag or every
  container, in that order. A named container missing from the target's Pods sets `Accepted=False` with
  `EngineContainerNotFound`.

### Lifecycle

A replica that appears in the target gets a group entry in `starting`, and its Pods are read on the next poll. A
replica that disappears loses its entry: the controller sends nothing for it and drops any reconfig it had in
flight, and the target's own controller removes the Pods. A role scaled to zero therefore leaves no entries, and
the conditions read `Empty` until a replica comes back; a replica that returns starts in `starting`, whatever the
entries said before.

A target that keeps its labels and is recreated under another name is the same set's target: the selector matches
it, the Pods are new, and every group starts over. A target that loses its labels stops matching, and the set
reports `TargetNotFound` until one matches again; the groups keep their entries and act on nothing meanwhile.

The controller does not add a finalizer. Deleting a set stops the session at the next reconcile. An action already
in flight finishes. Deleting a set does not reset, release or otherwise change the target or its Pods, and does
not remove the target. Without the object, nothing recovers the group.

A deleted set that is recreated starts every group over, because the status went with the object. A group that was
serving is admitted again, never reset.

## Recovery policy

Every policy lives in one ConfigMap, one key per policy. A set names its key in `spec.policy`. The waits follow the
model and the role: a decode group that pauses for recovery stops serving, while a prefill group can lose a rank
with less impact, so the two rarely want the same `diagnosisTimeout`.

`--ft-policies` names the ConfigMap, `iro-ft-policies` by default. Each key holds one policy as a YAML document:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: iro-ft-policies
  namespace: llm-d
data:
  default: |
    pollInterval: 1s
    confirmWindow: 2s
    diagnosisTimeout: 75s
    applyTimeout: 90s
    verifyTimeout: 2m
    unseenTimeout: 10m
    flapWindow: 2m
    capacityRestore: reset-pod
    maxAttempts: "3"
    reconcileAfter: 10s
  dsv4-decode: |
    diagnosisTimeout: 45s
  glm-prefill: |
    diagnosisTimeout: 2m
    capacityRestore: release
```

A policy key may set a subset of the keys below; the rest come from `default`, and then from the built-in defaults.
One object holds every deployment's waits, so a namespace has one thing to install and one thing to watch, and a
change to one key reloads only the sets that name it.

### Policy keys

| Key | Default | Read by | Bounds |
|---|---|---|---|
| `pollInterval` | 1s | [EngineObserver](#the-engineobserver) | how often the observer reads each rank |
| `confirmWindow` | 2s | reconcile | how long one plan must hold before a reconfig is sent |
| `diagnosisTimeout` | 75s | reconcile | time in `recovering` without a reconfig |
| `applyTimeout` | 90s | reconcile | time a reconfig may stay in flight |
| `verifyTimeout` | 2m | reconcile | how long a failed check after a reconfig is retried; `0` resets on the first failure |
| `unseenTimeout` | 10m | reconcile | time with no admitted member readable, while the workload itself is readable, before a reset; `0` waits forever |
| `flapWindow` | 2m | reconcile | C6 window for a reconfig that changes no membership |
| `capacityRestore` | `reset-pod` | reconcile | `reset-pod`, `reset-all` or `release` |
| `maxAttempts` | 3 | reconcile | attempts at one engine or workload call before it fails; it bounds no read |
| `reconcileAfter` | 10s | reconciler | how long after a reconcile that scheduled nothing, or failed, the set is read again |

One key belongs to the observer and one to the reconciler's own scheduling. The rest are read by the reconcile, which is
the only thing that decides and the only thing that acts on a group. The reconciler holds no timeout: it requeues
after `reconcileAfter` when a reconcile scheduled nothing or failed, and `maxAttempts` decides how often a failed
call is repeated. A single call is bounded by the engine plugin's own request timeout.

`confirmWindow` and `flapWindow` guard different things. `confirmWindow` runs from the first observation of one
plan, before the controller acts. `flapWindow` runs across incidents, after a reconfig that changed no membership. `maxAttempts` bounds a call by count, and nothing bounds a read by count: a call happens once per action, a read on
every trigger, so counting reads would measure the trigger rate rather than the fault.

A key that is absent, unreadable or outside its allowed values uses its next value: the one in `default`, then the
built-in one. The allowed values are a positive duration for every key except `verifyTimeout`, which may be zero,
one of `reset-pod`, `reset-all` or `release` for `capacityRestore`, and an integer of at least 1 for `maxAttempts`.

The manager never stops acting on a group because of a policy. A value it cannot use falls back, and the manager
logs the policy it loaded, counts the fallback and creates a `Warning` Event on the ConfigMap that names the key,
so a typo is visible without halting recovery.

The policies sit in a ConfigMap rather than in the spec because the sets of one deployment share one, and because a
ConfigMap key is its own field: a label value can hold characters an object name cannot, as `deepseek_v4_serving`
shows.

The manager reads the ConfigMap and does not create it, and editing it changes no generation a user owns. The
manager watches that one object and compares each key with the one it last loaded, so a change to one policy
reloads only the sets that name it.

## Controller architecture

```text
manager
  cache: EngineGroupSet, target, Pod and ConfigMap objects in the managed namespace
  observer: the engine plugin's EngineObserver, reading every rank on pollInterval
  reconciler: one queue for EngineGroupSet keys
  sessions: map[namespaced name]*session
    session
      engine plugin
      workload plugin
      policy
      groups: one controller per replica, each with its record from status.groups
```

| Piece | Responsibility |
|---|---|
| `EngineGroupSetReconciler` | watches the sets, their targets, their Pods and the policies ConfigMap, receives the observer's internal events, validates specs, reconciles every due group, writes status; it holds no timeout of its own |
| `session` | holds the engine, workload, policy, the observer's last report and one group controller per replica for one set |
| group controller | the existing per-group `Reconcile` state machine, reading and writing one `status.groups` entry; it reads the workload and takes members from the report |
| `EngineObserver` | the only reader of member state: reads every rank on `pollInterval`, reports the observation to the session and raises an internal event when it changed; decides nothing, writes nothing, calls the workload for nothing |
| plugin factories | build an engine or workload from manager-wide options |
| status store | the `EngineGroupSet` status subresource, as the group record |

The manager's cache is restricted to its own namespace from `POD_NAMESPACE`, and holds the sets, their targets,
their Pods and the policies ConfigMap. Pods are selected by the target's name label. The workload and the engine read the group through the
workload and engine contracts, as they do in the current implementation.

### Sessions

A session is created on the first reconcile for a set and kept in memory between reconciles. It holds one group
controller per replica, and each group controller's record comes from `status.groups`.

| Event | Session action |
|---|---|
| set created | create a session; every group starts in `starting` |
| set generation changed | stop the old session; create a new one; every group starts in `starting` |
| the matched target changed | stop the session; load a new one for the new target; every group starts in `starting` |
| set status changed | nothing: the reconciler's own status writes must not start another reconcile, and the watch passes only generation changes |
| replica added | create a group controller for it, in `starting` |
| replica removed | drop the group controller and its entry; its reconfig, if any, is dropped |
| set deleted | stop the session; return |
| status write conflict | the reconcile ends; the next reconcile reads the status it did not write |
| plugin, target or engine layout invalid | stop the session; no engine or workload call |

The session map is keyed by namespaced name and records the object's UID. A recreated object with the same name
replaces the old session.

A status write is the record, not a report, so the reconciler cannot ignore its failure. A set that cannot write
status does not act.

With `--ft-dry-run`, a session keeps its records in memory, writes no status, and skips actions. The status keeps
what the leader decided.

### Plugin configuration

`spec.workload` and `spec.engine` select the plugins. The spec has no plugin parameters.

```go
type EngineFactory interface {
    BindFlags(flags *flag.FlagSet)
    New() (engine.Engine, error)
}

type WorkloadFactory interface {
    BindFlags(flags *flag.FlagSet)
    New(reader client.Reader, writer client.Client, group GroupOptions) (workload.Workload, error)
}

type GroupOptions struct {
    Namespace string
    Selector  labels.Selector
}
```

Plugin configuration that is not per set stays in manager-wide flags:

| Source | Holds |
|---|---|
| workload plugin flags | default engine container names; a target annotation overrides them |
| engine plugin flags | API key, TLS, client timeout, and any base port the engine cannot infer |
| manager flags | namespace, leader election, dry run |

Flag changes in the deployment:

| Flag | Change |
|---|---|
| `--lws-namespace`, `--lws-name` | replaced by the set's namespace and `spec.selector` |
| `--lws-engine-containers` | default; the target annotation `llm-d.ai/engine-containers` overrides it |
| `--vllm-ranks-per-pod`, `--vllm-api-port` | removed; the engine plugin infers them from the Pods |
| `--vllm-store-port` | engine-wide default when the store port is not inferred |
| `--engine`, `--workload` | removed; `spec.engine` and `spec.workload` select the plugins |
| `--ft-*` timeouts | removed; the waits are in the policies ConfigMap |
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
the group can be reset. The rule reads the target object's annotation; an annotation on the Pod template alone is
not used.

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

### Telemetry

Telemetry becomes per group.

- A recorder is created with a set and replica identity, and every log line, metric and Event carries it.
- The `group` metric label is `<namespace>/<name>/<index>`.
- Kubernetes Events are emitted on the `EngineGroupSet`, so `kubectl describe egs` shows the incident series.
- Manager readiness becomes: the cache is synced, and every active session has completed a reconcile within a stale
  threshold derived from its timeouts. With no sets the manager is ready. An invalid set does not affect manager
  readiness; its `Accepted` condition reports the problem.
- Every reconcile records its trigger, `event`, `observer`, `deadline` or `requeue`, and the time from the trigger to
  the reconcile.

The status is the current record, written only by the leader. Events, metrics and logs are the history.

## Triggers

The manager reads a group when something happened to it, and also on a timer so that a missed event only delays a
reconcile.

| Trigger | Source | Arrives |
|---|---|---|
| Event | the cache: the set, its target, a Pod | when the object changes |
| Internal event | the [observer](#the-engineobserver) | when its report for a set changed |
| Deadline | the group record, through `Session.Next` | when a wait the controller is in runs out |
| Requeue | `reconcileAfter` in the [policy](#recovery-policy) | when nothing else was scheduled for the set |

A trigger decides when a reconcile runs. It never decides what the reconcile does: the reconcile reads the workload itself, takes
the members from the [report](#the-engineobserver), and the policy plans on that pair. Only the observer reads the
engine, and it does so on its own schedule, not on the trigger's.

### Who notices what

The observer exists because one kind of fault leaves no trace in the API. Everything else is seen by a watch.

| What happened | Noticed by | What follows |
|---|---|---|
| A rank died inside a running Pod | the observer, from the engine's own state | one internal event; the reconcile reads the member as `terminal` and the policy plans its removal |
| A Pod was deleted or is terminating | the Pod watch | a reconcile; `Discover` shows the member as lost, and it enters the observation as `terminal` |
| An engine container restarted in place | the Pod watch, on the restart count | a reconcile; the identity changed, so the members it held are lost |
| The target started or stopped recreating | the target watch | a reconcile; the group waits, and an incident opens on the reason |
| A replica appeared or disappeared | the target watch | a reconcile; the group entry is created, or dropped with its reconfig. A role scaled to zero is `Empty`, not degraded |
| No rank answers at all | the observer, whose report then shows every member unreachable | the reconcile acts on nothing, and resets the replica after `unseenTimeout` |
| The workload API refuses a read | nobody else: the reconcile's `Discover` fails | unseen, acted on by nothing, and the deadlines shift back once it works again |
| A policy key changed | the ConfigMap watch | the sessions of the sets that name that key reload |
| Nothing changed | the `Session.Next` deadline, then `reconcileAfter` | a reconcile, which reads the group and finds nothing to do |

### Sources

The reconciler watches one object kind per source. For a set, a target or a Pod it enqueues every set whose
`spec.selector` matches the object's labels. Taking the target and its Pods by label is what lets the object name
and the target name differ.

Sources come from the workload plugin, which names the kinds and the predicates and nothing about the mapping.

```go
// internal/workload
type Source struct {
    Object    client.Object
    Selector  labels.Selector
    Predicate predicate.Predicate
}
```

`lws` returns two sources:

| Object | Predicate |
|---|---|
| Target (`LeaderWorkerSet`) | create, delete, update |
| `Pod` with the target's name label | deletion, phase change, Ready condition, engine container restart |

The deployment puts the two labels on the workload object and on its Pod template, so both objects carry them and
one selector matches both.

The manager adds two sources of its own: the sets themselves, and the [policies ConfigMap](#recovery-policy), whose
change enqueues the sets that name the key that changed.

The set source is the primary watch and uses the same `Reconcile` as every other source. A status write changes
`resourceVersion` and leaves the generation alone, so it does not enqueue. With the status as the record, that
predicate is what keeps a reconcile from triggering itself.

### The EngineObserver

The engine reports a rank's failure in its own status API, and nothing in Kubernetes changes when it does: the
engine process stays up and its health endpoint keeps answering. A watch cannot see that fault.

The `EngineObserver` is the only component that reads member state. The reconcile never calls `Observe`: it takes the
last report and joins it with the Pods it reads itself. The observer belongs to the engine plugin, because reading
engine state is engine knowledge, and the manager runs one and gives it the Pods of every enrolled set from the
cache.

| Property | Value |
|---|---|
| Interval | `pollInterval`, 1s by default |
| Reads | each rank's state and health, for every Pod of every enrolled set |
| Produces | one `engine.Observation` per set: every member, its Pod, its identity and its state |
| Reports | the observation to the session, replacing the previous one, on every tick |
| Raises an event | when a set's report differs from the last one delivered, and for every set on the first read after the manager became the leader |
| Never | acts on the group, writes the status, or reads the workload |

The event is internal: the observer calls `Queue.Add(setKey)` on the reconciler's workqueue and stores the
observation in the session. No Kubernetes object is created for it, there is nothing to watch, and it needs no
permission.

The observation the reconcile used is the observer's word about the engine, and the reconcile treats it that way. It joins each
member to a Pod by identity, so a Pod replaced after the observer read leaves members whose identity no longer
matches, and those are lost. A reconcile that finds no report, or a report older than two ticks, acts on nothing: it
writes `unseenSince` and waits for the next one, because acting on state it cannot vouch for is what the safety
rules forbid.

A failed read is a state, `unreachable`, and appears in the report as an unreadable member. It does not make the
member `terminal`: only the engine driver decides that, and it never decides it from a timeout.

```go
// internal/engine
type SetPods struct {
    Set  types.NamespacedName
    Pods []workload.Pod
}

type Observer interface {
    // Run reads every rank of every set on the configured interval and reports each set's observation,
    // calling changed when it differs from the last one delivered. It returns when the context ends.
    Run(
        ctx context.Context,
        sets func() []SetPods,
        report func(types.NamespacedName, engine.Observation),
        changed func(types.NamespacedName),
    )
}
```

The engine contract gains `Observer() Observer`, so the manager runs the observer of the plugin the set selected.

### Acting on one observation

The controller sends a reconfig only after the same plan has held for `confirmWindow`, measured from the first
observation of that plan. The first-seen time is in `status.groups[].plan.firstSeen`, so a new leader continues the
wait.

The fingerprint is the plan's kind with its three member lists sorted: `participants`, `remove` and `add`. A member
ID is the engine's name and the Pod's identity, so a plan that names a member is confirmed for that Pod and no
other: replacing the Pod changes the identity, which changes the fingerprint and restarts the window. A plan that
names no member is pinned to its participants the same way. A fault that moves from one Pod to another is
therefore never confirmed as one fault.

This replaces a gate the per-group reconcile derived from the read interval, which was two reads of the same plan.
Reads now arrive at arbitrary times, so the gate is a duration.

### Missed triggers

A trigger can be lost: the manager may not hold the lease, the cache may not be synced, or a observer read may
fail. None of these loses the fault, because the requeue reads every set.

| Gap | Recovered by |
|---|---|
| no leader | the initial list on gaining the lease enqueues every set |
| cache not synced | the initial list |
| observer read failed | the next observer tick, and the requeue |
| event dropped | the requeue |

## Reconcile loop

### One reconcile of a set

```go
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    var egs irov1alpha1.EngineGroupSet
    if err := r.Get(ctx, req.NamespacedName, &egs); err != nil {
        if apierrors.IsNotFound(err) {
            r.sessions.Stop(req.NamespacedName)
            return ctrl.Result{}, nil
        }
        return ctrl.Result{}, err
    }

    if !egs.DeletionTimestamp.IsZero() {
        r.sessions.Stop(req.NamespacedName)
        return ctrl.Result{}, nil
    }

    resolved, condition := r.resolve(ctx, &egs)
    if condition != nil {
        r.sessions.Stop(req.NamespacedName)
        r.writeStatus(ctx, &egs, condition)
        return ctrl.Result{RequeueAfter: r.policy.ReconcileAfter}, nil
    }

    session, err := r.sessions.GetOrCreate(ctx, &egs, resolved)
    if err != nil {
        r.writeStatus(ctx, &egs, invalid(err))
        return ctrl.Result{RequeueAfter: r.policy.ReconcileAfter}, nil
    }

    // The reconciler holds no timeout. Each engine call has the engine plugin's request timeout, and the
    // deadlines of a reconfig live in the reconcile.
    reconcileCtx, cancel := context.WithCancel(ctx)
    session.Sync(ctx, &egs)  // adds and removes group controllers to match the target
    for _, group := range session.Due(r.now()) {
        session.Reconcile(reconcileCtx, group)  // writes the record before every action
    }
    cancel()

    session.WriteConditions(ctx)  // the set-wide conditions, when they changed
    return ctrl.Result{RequeueAfter: session.Next()}, nil
}
```

A reconcile handles every group that is due: the set was triggered, a deadline expired for that group, or the
requeue is due. Groups reconcile one after another, because they share one object and one status.
`MaxConcurrentReconciles` greater than one lets different sets reconcile at the same time, and controller-runtime
serializes reconciles for one set. `Session.Next` returns the shortest wait across the set's groups, so a group
with a deadline is not held back by one that is only due on the requeue.

`writeStatus` writes the subresource with the resourceVersion of the object it just read, and returns no error. A
conflict is a second writer on the same entry: the reconcile ends, and the next reconcile reads the entry it did not
write. Replicas of one set share an object, so their saves follow one another and never conflict with each other. `GetOrCreate` compares the
stored UID and generation; a mismatch stops the old session and creates a new one. A `resolve` failure has no
session to write a record, so it sets only the conditions and leaves `status.groups` as it was.

`resolve` performs these checks:

1. The workload and engine plugin names are registered.
2. `spec.selector` matches exactly one workload object in the namespace, and no other set selects it.
3. The workload plugin can read that target and resolve its engine container names.
4. The policy named by `spec.policy` was loaded, or `default`, or the built-in defaults.
5. The engine plugin can infer a member layout from the target's Pods.

A failure at any of these checks sets `Accepted=False` with a reason and a message. The session does not start. No engine or
workload call is made.

### One reconcile of a replica

Each due group reconciles once, and the per-group sequence is unchanged:

| # | The controller | Status it updates |
|---|---|---|
| 1 | `Discover` the Pods and compare them with the record | `unseenSince`, `pods` |
| 2 | in `starting`: wait for every member, admit them on a `Healthy` plan | `phase`, `members` |
| 3 | match the reported members to Pods | `members`, Pod member lists |
| 4 | check C1, C4 and C5 | conditions |
| 5 | ask the policy for `Plan`, or for `Progress` while a reconfig runs | `plan` |
| 6 | send a reconfig, verify one that succeeded, or reset | `plan`, `lastAction` |
| 7 | restore capacity | `lastAction` |
| 8 | write the record, then open the admitted ports | `lastAction`, `members` |
| 9 | write the set's aggregate conditions | `status.conditions` |

The per-group phases, deadlines, checks and actions are described in
[the controller page](../components/controller.md). This design changes where the record lives and who drives the
reconcile.

An engine can lose only as many ranks in place as its redundancy allows. While it reports no room for another
in-place removal, the policy returns `Wait` with the engine's own reason, so the reconcile waits instead of sending a
reconfig the engine would refuse, and the wait is charged to `diagnosisTimeout` like any other. The engine plugin
decides when a refusal is that kind, so a group is never reset for capacity the engine frees on its own.

### Errors and retries

A reconcile depends on two kinds of remote interaction, and they fail differently. A **read** it must have in order to
decide anything, and a **call** it makes to change something.

#### Reads

Two things must be there for a reconcile to decide: the Pods, which the reconcile reads itself, and the report, which the
observer produced. Neither has attempts.

| Missing | Means | What the reconcile does |
|---|---|---|
| `Discover` fails | the workload API refused the read | writes `unseenSince`, acts on nothing, and shifts the deadlines back when the read works again |
| no report, or one older than two ticks | the observer has not read the engine yet, or has stopped | writes `unseenSince`, acts on nothing, and `Ready` says `Unseen` |

There is no limit on how many times this repeats, because the number of reconciles says nothing: a burst of events
produces ten failed reads in a second and a quiet group one per `reconcileAfter`. Blindness of this kind is the
manager's own, so the reconcile never turns it into an action, and it never counts toward the reset below: once the
read works again, the deadlines shift back by the gap and `unseenSince` clears.

An engine that answers nothing is the other case, and the manager can see it: `Discover` works, and the report
shows every admitted member unreadable. The reconcile still acts on nothing, but this blindness is the replica's,
so it is bounded: once no admitted member has been readable for `unseenTimeout`, the replica is reset, with reason
`unseen`. A report with only some members unreadable is not blindness at all; the policy plans around them.

Both cases write the same `unseenSince`, and the next read tells them apart: a workload that can be read again ends
the first case, and only the second keeps the clock running.

#### Calls

| Call | On each failure | While `attempts < maxAttempts` | When the attempts are spent |
|---|---|---|---|
| `Probe` | recorded | the next reconcile probes again | `Failed`; the engine may still notice the fault through real traffic, so nothing follows |
| `Apply` | recorded | the next reconcile sends the same request | reconfig `failed`: the group resets |
| `Verify` | recorded | the next reconcile verifies again, until `verifyTimeout` | reset |
| `Reset`, `ResetAll`, `Release` | the Pod stays `removing` | the next reconcile repeats it | the call is retried on later reconciles; a workload failure is not the group's fault, so nothing escalates |
| `SetActivePorts` | logged | the next reconcile repeats it | best effort; the routing annotation stays as it was |

`Probe` is the one call whose purpose is to change what the engine's own peers see. A data-parallel engine notices
a dead peer only by running a collective step, so an idle group can sit on a dead rank indefinitely and the reconfig
that would remove it has nothing to act on. The reconcile calls it once on entering `recovering`, after the record is
saved, and the driver sends one short completion through each serving member, so the survivors run a step and hit the
failure. The observer's next tick reports what changed, so the loop closes without the reconcile reading anything.
It refreshes no member state and decides nothing, which is why it stays a call the reconcile makes and not something the
observer does on every tick; [the engine page](../components/engines/index.md#noticing-a-fault) owns what a driver
does there.

The attempts are bounded in time as well as in number: `applyTimeout` and `verifyTimeout` still run, so a burst of
events cannot spend every attempt in a millisecond and declare the action failed. The earlier of the two bounds
wins.

A retried `Apply` sends the same `reconfigID`, because the ID belongs to the reconfig and not to the attempt, and
the engine keys its work on that ID. A retry is therefore the same request, and an engine that already accepted it
answers `202` again. `Reset`, `ResetAll` and `Release` name Pods by UID, so a repeat cannot touch a replacement.

#### Everything else

| Situation | Handling |
|---|---|
| `Get` of the set fails | return the error; controller-runtime backs off |
| spec invalid, target missing, engine container missing or engine layout unknown | `Accepted=False`; no session; requeued after `reconcileAfter` |
| a policy key holds a value it cannot use | that value falls back to `default`, then to the built-in default; the manager logs it, counts it and creates an Event on the ConfigMap naming the key |
| status write fails | the reconcile does not act; requeued after `reconcileAfter` |
| status write conflicts | the reconcile ends; the next reconcile reads the status it did not write |

Engine and workload errors stay inside the state machine. They do not become reconcile errors, so
controller-runtime's backoff does not replace the controller's own deadlines.

### Deletion

A delete event stops the session and returns. No finalizer is set. An action already in flight finishes. The
controller sends nothing else for that set, and it does not reset, release or delete the target or its Pods.

A later set with the same name starts every group over, because the status went with the object.

### Leader change

The manager keeps leader election. Only the leader runs the reconciler and the observer. A new leader starts with an
empty session map and no reports. The first reconcile for each set reads `status.groups` and continues from the
record, including an in-flight reconfig, its acceptances and its deadlines; a reconcile that finds no report yet acts on
nothing, and the observer's first read for each set reports and enqueues it.

## RBAC

The manager uses a namespaced Role. It cannot read or write sets, Pods, ConfigMaps or Leases in another namespace.
The CRD is installed by a cluster administrator and is not part of the manager's permissions.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: llm-d-resiliency-operator
  namespace: llm-d
rules:
- apiGroups: ["iro.llm-d.ai"]
  resources: ["enginegroupsets"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["iro.llm-d.ai"]
  resources: ["enginegroupsets/status"]
  verbs: ["get", "update", "patch"]
- apiGroups: ["leaderworkerset.x-k8s.io"]
  resources: ["leaderworkersets"]
  verbs: ["get", "list", "watch"]
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch", "patch", "delete"]
- apiGroups: [""]
  resources: ["configmaps"]
  verbs: ["get", "list", "watch"]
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
| `enginegroupsets` get, list, watch | the cache |
| `enginegroupsets/status` get, update, patch | the record, written on every reconcile that acts |
| `leaderworkersets` get, list, watch | the target source, and `Discover` reads the target spec |
| `pods` get, list, watch, patch, delete | the Pod source, `Discover`, `SetActivePorts`, `Reset` and `ResetAll` |
| `configmaps` get, list, watch | the policies ConfigMap |
| `leases` get, create, update | leader election |
| `events` create, patch | incident and phase Events on the set |

The manager reads no journal, so the Role has no `configmaps` write for the group's own records, and no
permission to create one. The engine plugin may need to read a Secret for an API key; that permission belongs in
the Role next to the plugin that needs it.

If the manager runs in a separate operator namespace, the Lease rule moves to a Role and RoleBinding in that
namespace. The Role in the managed namespace keeps the set, workload, Pod, ConfigMap and Event rules.

## Deployment

Install the CRD once:

```sh
kubectl apply -f deploy/kubernetes/iro.llm-d.ai_enginegroupsets.yaml
```

Create the managed namespace, the RBAC and the policies:

```sh
kubectl create namespace llm-d
kubectl apply -f deploy/kubernetes/rbac.yaml
kubectl apply -f deploy/kubernetes/policies.yaml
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
        env:
        - name: POD_NAMESPACE
          valueFrom:
            fieldRef:
              fieldPath: metadata.namespace
        args:
        - --leader-elect
        - --leader-election-id=llm-d-resiliency-operator-leader
        - --enable-engine-ft
        - --ft-policies=iro-ft-policies
```

The manager watches the namespace in `POD_NAMESPACE`, set from `metadata.namespace` through the downward API, and
controller-runtime places the leader-election Lease in the manager's own namespace.

| Manager flag | Default | Meaning |
|---|---|---|
| `--ft-policies` | `iro-ft-policies` | the ConfigMap whose keys are the policies |
| `--ft-dry-run` | false | decide as usual, but only log what recovery would do and write no status |
| `--enable-engine-ft` | false | turns the controller on |

Plugin flags cover values shared by every set: the engine plugin's credentials, TLS and client timeout, and the
workload plugin's default engine container names. A target annotation can override the container names per
workload. They are not in the spec.

`replicas: 1` is enough for a leader-elected manager. `replicas: 2` provides failover; the second replica stays
idle until it acquires the Lease. Two managers must not watch the same namespace with different Lease names.

The manager holds no policy of its own beyond what the ConfigMap gives it: `--ft-policies` names one object, and
each set names the key it uses in `spec.policy`.

Create one set per target, selected by the deployment's labels. The target carries them, and so does its Pod
template:

```yaml
apiVersion: leaderworkerset.x-k8s.io/v1
kind: LeaderWorkerSet
metadata:
  name: dsv4-decode
  namespace: llm-d
  labels:
    llm-d.ai/deployment: deepseek_v4_serving
    llm-d.ai/role: decode
spec:
  leaderWorkerTemplate:
    workerTemplate:
      metadata:
        labels:
          llm-d.ai/deployment: deepseek_v4_serving
          llm-d.ai/role: decode
```

The example in [the API section](#example) enrolls that target. The manager starts the group without a restart, and
a target recreated under another name is picked up by the same selector.

## Safety

| Rule | How this design keeps it |
|---|---|
| One writer per set | one leader per manager, one manager per namespace, one owner per target, and one save per replica's entry at a time |
| The record is saved before every action | the status write is the save; a reconcile that cannot write it does not act |
| One reconfig in flight | the request lives in `status.groups[].plan.reconfigID`, and the reconcile refuses to plan while it is set |
| No action on a group the controller cannot see | an invalid spec, missing target, missing engine container or unknown engine layout starts no session; the reconcile keeps its unseen rules |
| The status is read as the record | the reconcile loads it, reads the workload itself and takes the members from the report; no status field stands in for an observation |
| A trigger is not an action | an event only decides when a reconcile runs; the reconcile reads the workload and the policy plans on the report and that read |
| Acting needs a confirmed plan | a reconfig needs the same plan held for `confirmWindow` |
| A missing trigger changes latency only | the requeue reads every set, so a lost event, a failed poll or a leader gap cannot hide a fault |
| Retries are bounded | a failed call is retried up to `maxAttempts` with the same request ID, and then fails; a read has no attempts and never becomes an action |
| Only the observer reads member state | the reconcile has no engine read at all, and it acts only on a report younger than two ticks |
| Namespace isolation | the cache and Role are namespaced; the target has the set's namespace |
| Engine and workload neutrality | the API exposes plugin names and a label selector, never a target kind, target name or rank; sessions use the existing contracts |
| A replica's record belongs to its slot | entries are keyed by the target's index, with Pod UIDs inside, so a replacement keeps the phase and the drain in progress |
| A confirmed fault belongs to one Pod | the confirm fingerprint is the plan with its member IDs, which carry the Pod's identity |
| Scaling to zero is not a fault | with `observedReplicas: 0` there are no entries, `Ready` and `Degraded` are false with `Empty`, and nothing is reset |
| Capacity the engine withholds is a wait | a policy that finds no room for another in-place removal returns `Wait`, and the reconcile does not send a reconfig the engine would refuse |
| A target has one owner | two sets whose selectors match the same target both report `SelectorConflict` and neither acts |
| A policy reaches one deployment | a change to one key in the ConfigMap reloads the sets that name that key and no others |
| Deleting a set is not a recovery action | deletion stops the loop and leaves the target and its Pods alone |
| A second writer is detected | a save compares the replica's entry with the one it last read or wrote, and reports a conflict when they differ |

## Appendix: status at each timeline reconcile

[The recovery timeline](../figures/recovery-timeline.svg) shows one member dying and coming back, as the Pods and
members that the workload and the engine report. This appendix gives the `status` the manager writes after the
reconcile that produces each row.

The rows assume a set with one replica of four Pods with one rank each, an engine that can grow,
`capacityRestore: reset-pod`, and a `confirmWindow` that has passed at every row that acts. The figure names
members `m0`-`m3`; the status carries the engine's own names, `dp0`-`dp3` for vLLM. Timestamps are illustrative.
Where the figure folds several reconciles into one row, the row shows the status after the last of them, and `Accepted`
is `True` with `Valid` throughout. The set-wide conditions and `status.target` are in the [example](#example).

Each block shows `status.groups[0]` of a set whose only replica is the one in the figure.

| Row | `phase` | `Ready` | `Progressing` | `Degraded` | `plan` | `lastAction` | `incident` | `members` |
|---|---|---|---|---|---|---|---|---|
| t0 | serving | True `Serving` | False `Idle` | False `Full` | `Healthy`, `none` | none | none | four admitted, none with a detail |
| t1 | recovering | False `Recovering` | True `Recovering` | True `BelowFull` | `Change`, remove `dp3@identity-d1`, `proposed` | `Probe`, `Succeeded`, 1 attempt | open, affected `dp3@identity-d1` | `dp3` terminal, the other three unhealthy |
| t2 | serving | True `Serving` | False `Idle` | True `BelowFull` | `Change`, remove `dp3@identity-d1`, `succeeded` | `Verify`, `Succeeded`, 1 attempt | none: `Verify` closed it with `Shrunk` | `dp3` excluded |
| t3 | serving | True `Serving` | True `RestoringCapacity` | True `BelowFull` | `Healthy`, `none` | `Reset`, `Succeeded`, 1 attempt | none | three admitted; `dp3` went with its Pod |
| t4 | serving | True `Serving` | True `ReconfigInFlight` | True `BelowFull` | `Change`, add `dp3@identity-d2`, `sent`, `iro-ft-9a04`, three accepted | `Apply`, `InProgress`, 1 attempt | none | `dp3@identity-d2` is a `candidate` |
| t5 | serving | True `Serving` | False `Idle` | False `Full` | `Healthy`, `none` | `Verify`, `Succeeded`, 1 attempt | none | four admitted |

`reason` carries the policy's sentence for the plan it acted on, then the controller's own words for what it did:
`4 ranks healthy` at t0, `remove dead dp3@identity-d1 (dead)` at t1, `reconfig iro-ft-7c1e succeeded` until the
check runs and `verified` at t2, and `3 ranks healthy` at t3 and t4. At t3 the policy returns a `Healthy` plan
while the restore runs; the restore is an action, so it has no plan and shows only in `lastAction`.

A Pod's serving ports are not in the status. pod-3 keeps its port while `dp3` is admitted and loses it once the
member is excluded. An action's targets are not in the status either: `pods[].removing` names the Pod while it is
being replaced, and Events hold it after that.

### t0: serving, nothing in flight

```yaml
status:
  observedGeneration: 1
  groups:
  - index: 0
    phase: serving
    reason: 4 ranks healthy
    since: "2026-12-14T09:58:00Z"
    pods:
    - {name: pod-0, uid: a1, identity: identity-a1}
    - {name: pod-1, uid: b1, identity: identity-b1}
    - {name: pod-2, uid: c1, identity: identity-c1}
    - {name: pod-3, uid: d1, identity: identity-d1}
    members:
    - {id: dp0@identity-a1, state: admitted}
    - {id: dp1@identity-b1, state: admitted}
    - {id: dp2@identity-c1, state: admitted}
    - {id: dp3@identity-d1, state: admitted}
    plan: {kind: Healthy, reason: 4 ranks healthy, disposition: none}
```

### t1: the fault

```yaml
status:
  observedGeneration: 1
  groups:
  - index: 0
    phase: recovering
    reason: remove dead dp3@identity-d1 (dead)
    since: "2026-12-14T10:00:01Z"
    pods:
    - {name: pod-0, uid: a1, identity: identity-a1}
    - {name: pod-1, uid: b1, identity: identity-b1}
    - {name: pod-2, uid: c1, identity: identity-c1}
    - {name: pod-3, uid: d1, identity: identity-d1}
    members:
    - {id: dp0@identity-a1, state: admitted, detail: 'unhealthy: nccl timeout mask=[3]'}
    - {id: dp1@identity-b1, state: admitted, detail: 'unhealthy: nccl timeout mask=[3]'}
    - {id: dp2@identity-c1, state: admitted, detail: 'unhealthy: nccl timeout mask=[3]'}
    - {id: dp3@identity-d1, state: admitted, terminal: true, detail: dead}
    plan:
      kind: Change
      reason: remove dead dp3@identity-d1 (dead)
      participants: [dp0@identity-a1, dp1@identity-b1, dp2@identity-c1]
      remove: [dp3@identity-d1]
      disposition: proposed
      firstSeen: "2026-12-14T10:00:01Z"
    lastAction: {kind: Probe, startedAt: "2026-12-14T10:00:01Z", finishedAt: "2026-12-14T10:00:02Z", attempts: 1, result: Succeeded, message: no member served a completion; 3 paused}
    incident:
      id: inc-7c1e
      opened: "2026-12-14T10:00:01Z"
      cause: remove dead dp3@identity-d1 (dead)
      affected: [dp3@identity-d1]
      pods: [pod-3]
      nodes: [gpu-node-4]
```

The Pod holding the dead member is still there and still running: its container is alive and the workload reports
what it sees. The member is the part that is `terminal`, and the Pod keeps its port because the member is still
admitted.

### t2: the shrink

```yaml
status:
  observedGeneration: 1
  groups:
  - index: 0
    phase: serving
    reason: verified
    since: "2026-12-14T10:00:04Z"
    pods:
    - {name: pod-0, uid: a1, identity: identity-a1}
    - {name: pod-1, uid: b1, identity: identity-b1}
    - {name: pod-2, uid: c1, identity: identity-c1}
    - {name: pod-3, uid: d1, identity: identity-d1}
    members:
    - {id: dp0@identity-a1, state: admitted}
    - {id: dp1@identity-b1, state: admitted}
    - {id: dp2@identity-c1, state: admitted}
    - {id: dp3@identity-d1, state: excluded, terminal: true, detail: dead}
    plan:
      kind: Change
      reason: remove dead dp3@identity-d1 (dead)
      participants: [dp0@identity-a1, dp1@identity-b1, dp2@identity-c1]
      remove: [dp3@identity-d1]
      disposition: succeeded
      firstSeen: "2026-12-14T10:00:01Z"
    lastAction: {kind: Verify, startedAt: "2026-12-14T10:00:05Z", finishedAt: "2026-12-14T10:00:05Z", attempts: 1, result: Succeeded, message: 3 members generated 8 tokens}
```

There is no `incident`: `Verify` closed it with outcome `Shrunk`. The plan stays `succeeded` until the policy
returns another one, and `firstSeen` stays at the moment the plan first appeared. pod-3 is still there, with
nowhere to route because its only member is excluded.

### t3: capacity restore in flight

```yaml
status:
  observedGeneration: 1
  groups:
  - index: 0
    phase: serving
    reason: 3 ranks healthy
    since: "2026-12-14T10:00:04Z"
    pods:
    - {name: pod-0, uid: a1, identity: identity-a1}
    - {name: pod-1, uid: b1, identity: identity-b1}
    - {name: pod-2, uid: c1, identity: identity-c1}
    - {name: pod-3, uid: d2, identity: identity-d2}
    members:
    - {id: dp0@identity-a1, state: admitted}
    - {id: dp1@identity-b1, state: admitted}
    - {id: dp2@identity-c1, state: admitted}
    plan: {kind: Healthy, reason: 3 ranks healthy, disposition: none}
    lastAction: {kind: Reset, startedAt: "2026-12-14T10:00:06Z", finishedAt: "2026-12-14T10:00:07Z", attempts: 1, result: Succeeded, message: pod-3 deleted}
```

The excluded member went with its Pod, so `members` lists three, and the replacement Pod has no member and no port
until the engine reports one.

### t4: the grow

```yaml
status:
  observedGeneration: 1
  groups:
  - index: 0
    phase: serving
    reason: 3 ranks healthy
    since: "2026-12-14T10:00:04Z"
    pods:
    - {name: pod-0, uid: a1, identity: identity-a1}
    - {name: pod-1, uid: b1, identity: identity-b1}
    - {name: pod-2, uid: c1, identity: identity-c1}
    - {name: pod-3, uid: d2, identity: identity-d2}
    members:
    - {id: dp0@identity-a1, state: admitted}
    - {id: dp1@identity-b1, state: admitted}
    - {id: dp2@identity-c1, state: admitted}
    - {id: dp3@identity-d2, state: candidate, detail: healthy}
    plan:
      kind: Change
      reason: add dp3@identity-d2 (healthy)
      participants: [dp0@identity-a1, dp1@identity-b1, dp2@identity-c1]
      add: [dp3@identity-d2]
      disposition: sent
      firstSeen: "2026-12-14T10:00:40Z"
      reconfigID: iro-ft-9a04
      sentAt: "2026-12-14T10:00:41Z"
      acceptances: [{member: dp0@identity-a1, accepted: true}, {member: dp1@identity-b1, accepted: true}, {member: dp2@identity-c1, accepted: true}]
    lastAction: {kind: Apply, startedAt: "2026-12-14T10:00:41Z", attempts: 1, result: InProgress, message: 3 of 3 participants accepted}
```

The new member is a `candidate`: it reads healthy and its Pod is up, and it serves traffic only once the reconfig
admits it.

### t5: full again

```yaml
status:
  observedGeneration: 1
  groups:
  - index: 0
    phase: serving
    reason: 4 ranks healthy
    since: "2026-12-14T10:00:04Z"
    pods:
    - {name: pod-0, uid: a1, identity: identity-a1}
    - {name: pod-1, uid: b1, identity: identity-b1}
    - {name: pod-2, uid: c1, identity: identity-c1}
    - {name: pod-3, uid: d2, identity: identity-d2}
    members:
    - {id: dp0@identity-a1, state: admitted}
    - {id: dp1@identity-b1, state: admitted}
    - {id: dp2@identity-c1, state: admitted}
    - {id: dp3@identity-d2, state: admitted}
    plan: {kind: Healthy, reason: 4 ranks healthy, disposition: none}
    lastAction: {kind: Verify, startedAt: "2026-12-14T10:00:52Z", finishedAt: "2026-12-14T10:00:52Z", attempts: 1, result: Succeeded, message: 4 members generated 8 tokens}
```

`since` still dates from the moment the group served again after the shrink: the phase never left `serving` while
capacity came back. The member's name stays `dp3` and its identity is the replacement Pod's.
