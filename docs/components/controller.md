# Controller

## What it does

The controller keeps the engine groups of a namespace serving through faults. It reconciles `EngineGroupSet`
objects: one object enrols one target workload object, found by a label selector, and covers every replica that
target runs. When members die, it removes them in place so the rest keep serving. Once a replica serves again, it
brings the failed Pods back. It resets a replica only when nothing smaller can work, and it never gives up.

It owns everything that is not specific to an engine or a workload: the phases and their deadlines, whether a
Pod belongs to the same replica, matching Pods to members, saving state before acting, resets, bringing capacity
back, and the checks every plan must pass. It reads only the engine-neutral [`Member`](engines/index.md#objects)
fields and [`Pod`](workloads/index.md#objects) facts.

The object's status is the controller's state. There is no journal: each replica's entry in `status.groups` is
the record the next reconcile reads back, so a new leader continues where the last one stopped.

## What it talks to

![IRO manager, its plugins and what they talk to](../figures/architecture.svg)

| With | Calls | When | Gets back |
|---|---|---|---|
| Leader election | | always | the right to act: only the leader reconciles and observes |
| `EngineGroupSet` | `Status().Update` | before every action, and after each change | the stored status, or a conflict |
| [Workload](workloads/index.md) | `Discover` | every reconcile | the target the selector matched, and every replica's Pods |
| | `Reset`, `ResetAll`, `Release` | when Pods must go | nothing; the next `Discover` shows the result |
| | `SetActivePorts` | after a reconcile that saved the record, when a Pod's reported ports differ | nothing; the Pod's routing annotation changes |
| Observer | reports | every `pollInterval` | each member, its Pod and its state |
| [Engine driver](engines/index.md#driver) | `Probe` | once, when a fault starts | whether the engine still answers |
| | `Apply` | to send a reconfig | which members accepted it |
| | `Verify` | after a reconfig succeeds | whether those members can generate |
| [Engine policy](engines/index.md#policy) | `Plan` | every reconcile, with no reconfig in flight | `Healthy`, `Wait`, `Change` or `Unrecoverable` |
| | `Progress` | every reconcile, with a reconfig in flight | `NotStarted`, `Running`, `Succeeded` or `Failed` |
| Policies ConfigMap | read | when a session is built or rebuilt | the waits this set uses |
| [Telemetry](telemetry.md) | `Recorder` | whenever something happens | nothing: best effort, never read back |

The step makes no engine read. Member state arrives only as the observer's report, and the step joins it with the
Pods it reads itself. It never calls the traffic router. After a reconcile that saves the record, it tells the
workload which ports the router may use: the ports of admitted members. The router filters those ports by the
engine's native health, and a member that leaves loses its port. See [routing](routing.md).

## The life of a group

![Controller phases: starting, serving, recovering](../figures/phases.svg)

Every replica is in one of three states. There is no final state: the controller never gives up on a replica.

| State | Meaning | The controller |
|---|---|---|
| `starting` | the replica is coming up: a new replica, or one that was just reset | waits for every member, then admits them all. No deadline: how fast it comes up is the workload's call. |
| `serving` | the replica serves, maybe with fewer members than it started with | checks the result of a recovery it just made, and [brings failed Pods back](#getting-back-to-full) |
| `recovering` | the engine reports a fault | removes dead members in place with a [reconfig](#repairing-a-fault), or retries |

| From | To | When |
|---|---|---|
| `starting` | `serving` | every member is up: the policy says `Healthy` |
| `serving` | `recovering` | the engine reports a fault: the policy says anything but `Healthy`, other than adding members back |
| `recovering` | `serving` | the fault is repaired: the policy says `Healthy`, or the reconfig succeeded |
| `serving` or `recovering` | `starting` | recovery in place cannot help, so the controller [resets the replica](#resetting-the-group) |

Replicas are independent: a fault in one leaves the others serving.

## Every reconcile

![One controller step: discover, decide, act, restore capacity, open ports](../figures/controller-step.svg)

A reconcile of a set happens when something happened to it, or when its own timer comes due:

| Trigger | Source |
|---|---|
| the set, its target or one of its Pods changed | the Kubernetes watches |
| the policies ConfigMap changed | its watch, which enqueues every set |
| the observer's report changed | the observer's event |
| the set's own timer | `reconcileAfter`, when nothing else is scheduled |

One reconcile then runs, in this order:

1. **Read the target.** `Discover` the Pods and compare them with each replica's record.
2. **Check the report.** A missing report, or one older than two polls, leaves every replica unseen; the
   reconcile ends there. See [when it cannot see the group](#when-it-cannot-see-the-group).
3. **Reconcile each replica that is due**, one after another, because they share one status: read the members
   from the report, check [C1, C4 and C5](#safety-checks), ask the policy, act, restore capacity, open ports.
4. **Write the set's conditions**, and drop the entries of replicas the target no longer has.

A reconcile holds no timeout; the waits are in the [policies ConfigMap](#configuration). The next one is
scheduled at `reconcileAfter`, or sooner when a trigger arrives.

## Taking over

Only the elected leader reconciles and observes. A new leader reads each set's status and continues from the
record, so it picks up a recovery where the last leader stopped.

| The status holds | The new leader |
|---|---|
| no entry for a replica | starts it over in `starting`. A replica that serves is admitted again, not reset. |
| a phase, no reconfig in flight | continues in that phase. Its deadlines restart. |
| a reconfig in flight | follows its `Progress`. It sends the same reconfig again only if no acceptance was saved and `Progress` says `NotStarted` (see [sending a reconfig](#sending-a-reconfig)). |
| a plan waiting out its window | continues the window from `plan.firstSeen` |
| a call that failed and has attempts left | retries it on the next reconcile |
| `Verifying` members | continues the check |

Every save writes the replica's entry back into the object it read, and reports a conflict when another writer
moved that entry in the meantime. A conflict drops the session; the next reconcile reads what was saved.

See the [leader-change example](../failures/leader-dies.md) for an engine-specific recovery.

## Seeing the group

### Same group or a new one?

The workload only reports Pods as they are now. The controller decides what they mean by comparing them with the
Pods saved in its record.

![Deciding on Discover whether this is the same group or a new one](../figures/adopt.svg)

| Pod compared with the record | Meaning | Controller does |
|---|---|---|
| saved, same identity, not `Terminating` | unchanged | nothing |
| saved as `Removing`, now gone or `Terminating` | the `Reset` or `Release` is happening | forgets it once it is gone |
| saved, not `Removing`, now gone or `Terminating` | its members are lost | adds them to the observation as Terminal ([lost members](engines/index.md#members)), so the policy plans as usual and a reconfig can remove them |
| saved, not `Removing`, same UID with a new identity: an engine container restarted in place | its members are lost. The restarted container's members are not in the group. | the same for the old members. It keeps the Pod's old identity while it tracks them, so once a reconfig removed them the Pod is [restored](#getting-back-to-full) like a failed Pod. The new members are never candidates. A Pod that restarts before its members were recorded is only a slower start. |
| not saved, `Starting` | a replacement Pod is loading | saves it and waits |
| not saved, `Ready` | a replacement Pod is up | its members, as the report shows them, are candidates |

A `ResetAll` is owed when every saved Pod is `Removing`. Until none of them remain, the controller repeats it
and acts on nothing else. Then no saved Pod is left, and the new Pods form a new group.

While `starting`, every Pod belongs to the replica being started. The controller records the Pods again on
every reconcile and does not match or check members. On the first `Healthy` plan it admits every member it saw.

### Pods and members

`Discover` reports Pods. The report lists members, each with the Pod it runs on. The controller joins the two by
`Member.ID()` (`m3@identity-d1`) and keeps each member as:

| In the record | Meaning |
|---|---|
| `candidate` | a member the report shows, not yet admitted |
| `admitted` | a member of the group |
| `excluded` | a member a reconfig removed. Its Pod is usually on the way out. |
| `rejected` | a member that could not be admitted, or whose Pod could not be replaced |

A member that is not there in a reconcile is `Unknown` and is never `Terminal`: only the engine reports a member
dead.

### Members it cannot read

An unreachable or unreadable member is `Unknown`, never `Terminal`. The policy plans around it, and no plan may
name it for removal: only a member the engine reports dead may leave the group ([C1](#safety-checks)). The
report says why in the member's `detail`.

### When it cannot see the group

Two things prove nothing about the group: a failed `Discover`, and the absence of a fresh report. IRO may be the
one cut off. The controller keeps the phase, opens no incident, asks for no plan, notes the time in
`UnseenSince`, and pauses its deadlines. When it sees the group again, its deadlines move forward by the time it
could not see.

Blindness of this kind is the manager's own, so it never becomes an action: nothing is reset because IRO could
not read. An engine that answers nothing is different, and it arrives as a report in which every member reads
`Unreachable`: the policy then plans `Wait`. Once no admitted member has been readable for `unseenTimeout`, the
replica is reset (reason `unseen`).

See the [unreadable-group example](../failures/iro-blind.md).

## Deciding

### What the plans mean

| Plan | The controller |
|---|---|
| `Healthy` | nothing to do; closes an open incident |
| `Wait` | waits, and the diagnosis deadline counts |
| `Change` | sends a reconfig, once the plan has held for the confirm window |
| `Unrecoverable` | resets the replica |

The policy is pure: the same report, record and time give the same plan. Before acting on a `Change`, the plan
must hold for the confirm window. The window restarts when the plan changes, and a member ID carries its Pod's
identity, so a fault that moves to another Pod is never confirmed as one fault.

### Safety checks

| Check | Rule |
|---|---|
| C1 | a member leaves the group only when the report says it is `Terminal` |
| C4 | an excluded member stays dead. If it serves again, the replica is reset |
| C5 | a member serves only after it is admitted. An unadmitted member that serves resets the replica |

A plan that breaks a check is never sent.

## Repairing a fault

### Sending a reconfig

The reconfig is saved in the record before `Apply`, and its acceptances are saved after. `Apply` is retried up
to `maxAttempts` times, and every attempt sends the same reconfig ID, so the engine sees one request. A reconfig
is never resent after a member accepted it.

### Deadlines

| | No reconfig in flight | Reconfig in flight |
|---|---|---|
| Deadline | `diagnosisTimeout`, from the fault | `applyTimeout`, from when the reconfig was sent |
| Catches | an engine that never reaches a state IRO can act on | a reconfig that never finishes |

Deadlines are paused while the workload reports `Recreating`, and while IRO cannot see the group. Both restart
when a new leader takes over. A new group drops the reconfig in flight: the workload is already replacing
everything.

### Checking the result

Members a reconfig touched are checked with `Verify`. A failed check is retried until `verifyTimeout`; then the
replica is reset.

## Getting back to full

A Pod whose members are all excluded is asked to go with `Reset`, and the workload brings a replacement. The
replacement's members join as candidates and are admitted by a reconfig that adds them.

`capacityRestore` says what happens instead when the engine cannot grow: `reset-pod` asks the Pod to go, `reset-all`
resets the whole replica, `release` gives the Pod back to the workload.

## Resetting the group

A reset deletes the replica's Pods with `ResetAll` and returns it to `starting`. It is the last resort: an
unrecoverable plan, a deadline that ran out, a failed reconfig or check, a flap, or a check that a member broke.
The reset names the saved Pods by UID, and is repeated until they are gone.

## Dry run

`--ft-dry-run` decides as usual, logs what it would do, and skips every action. The record stays in memory and
the status keeps what the leader decided. See [telemetry](telemetry.md) for where the lines go.

## Guarantees

| Guarantee | How |
|---|---|
| One writer per replica | runs only on the elected leader. A save replaces the replica's entry in the object it read, and conflicts when another writer moved that entry. |
| At most one run per reconfig | saved before `Apply`, acceptances saved after. Sent again, same ID, only when the send was never confirmed and `Progress` says `NotStarted`, or while a failed attempt still has attempts left. |
| No action on a replica it cannot see | a failed `Discover` or a missing report ends the reconcile before any plan is asked for. |
| Faults come first | capacity is restored only while `serving` |
| A failed save never advances the phase | the in-memory state keeps the last saved phase |
| Resets hit only what failed | `Reset` names the failed Pods by UID; `ResetAll` names the saved Pods by UID. Both are repeated until those Pods are gone. |
| Never gives up on its own | no reset budget and no final state. The workload's restart policy paces resets and decides when to stop. |
| No startup deadline | `starting`, and a reset Pod coming back, take as long as they need |
| Scaling to zero is not a fault | a target with no replicas leaves no entries, and no replica is degraded or reset |

## Configuration

The manager watches the namespace in `POD_NAMESPACE`. The waits live in one ConfigMap per namespace,
`--ft-policies` (default `iro-ft-policies`). One key per policy,
each a document of the waits, and a `default` key for what a policy leaves out. A set names its key in
`spec.policy`; a value that key omits or writes wrongly comes from `default`, then from the built-in default.

| Wait | Default | Bounds |
|---|---|---|
| `pollInterval` | 1s | how often the observer reads each member |
| `confirmWindow` | 2s | how long one plan must hold before a reconfig is sent |
| `diagnosisTimeout` | 75s | time in `recovering` without a reconfig |
| `applyTimeout` | 90s | time a reconfig may stay in flight |
| `verifyTimeout` | 2m | how long a failed check after a reconfig is retried. 0 resets on the first failure. |
| `unseenTimeout` | 10m | how long no admitted member may be readable before the replica is reset. 0 waits forever. |
| `flapWindow` | 2m | window for check C6 |
| `reconcileAfter` | 10s | how long after a reconcile that scheduled nothing the set is read again |
| `capacityRestore` | `reset-pod` | see [getting back to full](#getting-back-to-full) |
| `maxAttempts` | 3 | attempts at one `Apply` before it fails |

Manager flags:

| Flag | Default | Meaning |
|---|---|---|
| `--enable-engine-ft` | `false` | turn the controller on (needs `--leader-elect`) |
| `--ft-dry-run` | `false` | decide as usual, but only log what recovery would do. See [dry run](#dry-run). |
| `--ft-policies` | `iro-ft-policies` | the ConfigMap whose keys are the policies |

Each engine and workload implementation registers its own flags.

## API reference

### Interface

```go
type Reconciler struct {
    Reader, Writer client.Reader / client.Client
    Engines        map[string]EngineFactory
    Workloads      map[string]WorkloadFactory
    Policies       Policies
    Recorder       Recorder
    DryRun         bool
}

func (reconciler *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error)
```

A set is reconciled on every trigger the controller watches, and at `reconcileAfter`. A session holds one
controller per replica; each one's record is the replica's entry in the status.

```go
type Controller interface {
    Reconcile(ctx context.Context, group *workload.Group, observation engine.Observation) error
}
```

A nil group means the workload could not report the replica, which is blindness and never an action.

### Objects

```go
type Config struct {
    PollInterval     time.Duration   // 1s
    ConfirmWindow    time.Duration   // 2s
    DiagnosisTimeout time.Duration   // 75s
    ApplyTimeout     time.Duration   // 90s
    VerifyTimeout    time.Duration   // 2m
    UnseenTimeout    time.Duration   // 10m: how long no admitted member may be readable before a reset
    FlapWindow       time.Duration   // 2m: check C6
    ReconcileAfter   time.Duration   // 10s
    MaxAttempts      int32           // 3
    CapacityRestore  CapacityRestore // reset-pod (default) | reset-all | release
    DryRun           bool
}

type Phase string // starting | serving | recovering

type CapacityRestore string // reset-pod | reset-all | release

type MemberState string // candidate | admitted | excluded | rejected

// PodRecord is what the controller remembers about one Pod.
type PodRecord struct {
    Name     string
    Identity string
    Removing bool // asked to go, through Reset, ResetAll or Release
}

// CallRecord is the last call the controller made for this replica, and how many times it has tried.
type CallRecord struct {
    Kind     string // Apply
    Started  time.Time
    Attempts int32
    Result   string // InProgress | Retrying | Succeeded | Failed
    Message  string
}

// Record is one replica's state: the entry in status.groups.
type Record struct {
    Phase  Phase
    Since  time.Time // when the phase started. The diagnosis deadline counts from here.
    Reason string

    Pods    map[string]PodRecord // by UID. Also what ResetAll names.
    Members map[MemberID]MemberState

    Plan      *Plan     // the policy's answer being confirmed
    PlanSince time.Time // the confirm window counts from here

    Reconfig      *Reconfig // in flight, nil when none
    ReconfigSince time.Time // the apply deadline counts from here
    Acceptances   []Acceptance
    Verifying     []MemberID // members of a reconfig that succeeded, not yet checked with Verify

    LastNoChangeReconfig time.Time // check C6
    VerifyFailedSince    time.Time
    UnseenSince          time.Time // Discover failed, or no fresh report

    LastCall *CallRecord // the last call, with its attempts
    Incident *Incident   // the open incident, nil when none. Closed ones go to telemetry.
}
```

`Reconfig`, `Acceptance` and `MemberID` come from the [engine](engines/index.md#objects). `Incident` comes
from [telemetry](telemetry.md#objects). The record is stored in the status of the `EngineGroupSet`, one entry
per replica; see [the design](../design/namespaced-controller.md) for the field names it carries.

### New

Builds the controller for one replica and loads its record.

| | |
|---|---|
| **Input** | a [`Workload`](workloads/index.md#interface), an [`Engine`](engines/index.md#interface), a `Store`, a [`Recorder`](telemetry.md#interface), a [`Config`](#objects) |
| **Output** | a `Controller`, or an error |
| **Side effects** | `Store.Load` |

```go
New(...) // no entry for this replica:                Record{Phase: starting}
New(...) // leader changed during a reconfig:         Record{Phase: recovering, Reconfig: iro-ft-7c1e, ...}
New(...) // the entry cannot be read:                 error. The reconciler logs it and tries again.
New(...) // a save conflicted:                        the session is dropped and rebuilt.
New(...) // a phase this version does not know:       starting
```

### Reconcile

Reconciles one replica from the workload's read and the observer's report. See [every reconcile](#every-reconcile).

| | |
|---|---|
| **Input** | the replica's Pods, or nil when the workload could not report it, and the observation the observer reported |
| **Output** | `nil`, or an error that the reconciler logs. An error before a save leaves the recorded state as it was. |
| **Side effects** | any of the status save, `Probe`, `Apply`, `Verify`, `Reset`, `ResetAll`, `Release`, and [`Recorder`](telemetry.md#interface) calls for what happened |
