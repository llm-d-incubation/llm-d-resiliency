# LWS workload

How LeaderWorkerSet implements the [workload](index.md) contract. Code: `internal/workload/lws`.

## Workload

| Contract | LWS |
|---|---|
| Group | the LWS the set's selector matches, with one `Group` per replica. Pods carry `leaderworkerset.sigs.k8s.io/name: <lws>`, `group-index: <n>` and `worker-index: <i>`; a Pod is `<lws>-<n>` for worker 0 and `<lws>-<n>-<i>` otherwise |
| Required spec | `size >= 1`, `groupIdentity: Ordinal` or unset, `restartPolicy` unset, `RecreateGroupOnPodRestart` or `None` |
| `Pod.Index` | label `leaderworkerset.sigs.k8s.io/worker-index`. |
| `Pod.Identity` | a hash of the Pod UID and, per engine container, its ID and restart count. Engine containers are `--lws-engine-containers`, by default every container in `spec.containers`. Init containers, native sidecars included, count only when named. Changing the flag changes every identity, which IRO reads as a new group. |
| `Pod.Node` | `spec.nodeName` |
| `Pod.State` | `Terminating` when the Pod is being deleted. `Ready` when every container runs and the Pod has an IP. Otherwise `Starting`. |
| `Pod.ActivePorts`, `Pod.ActivePortsSet` | the parsed `llm-d.ai/active-ports` value. An empty value is an empty list with `ActivePortsSet` true; an absent or invalid value leaves `ActivePortsSet` false. |
| `Recreating` | the leader Pod is missing or terminating, carries `leaderworkerset.sigs.k8s.io/group-recreate-pending`, or is newer than a worker (LWS replaced it while old workers remain). Under `RecreateGroupOnPodRestart`, also any Pod terminating or with a restarted or exited container. |
| `RecreateStopped` | the leader Pod carries `leaderworkerset.sigs.k8s.io/group-restart-budget-exhausted` |
| `Discover` fails | `ErrNoTarget` or `ErrAmbiguousTarget` when the selector matches none or several LWS objects, the LWS is being deleted or cannot be read, its spec is not supported, or a Pod's labels and name do not match its group and worker index |
| `Reset` | under `RecreateGroupOnPodRestart`: `ErrUnsupported`, because deleting any Pod recreates the whole group. Under `None`: delete each named worker with a UID precondition, and LWS recreates each one alone. A list that names a replica's leader: `ErrUnsupported` before anything is deleted, because deleting it takes its workers with it. |
| `ResetAll` | delete the named replica's leader with a UID precondition and foreground propagation, so the old leader stays `Terminating` until its workers are gone. `NotFound` or `Conflict` count as done. |
| `Release` | `ErrUnsupported`: LWS cannot remove a chosen Pod from a running group |
| `SetActivePorts` | read the Pod, check its UID, and patch `llm-d.ai/active-ports` with the sorted, comma-separated ports. An absent or replaced Pod, an unchanged value, or a Kubernetes conflict counts as done. |
| Flags | `--lws-engine-containers` (each Pod must have at least one of them, or `Discover` fails; leader and workers may name theirs differently). The namespace and the target come from the set's namespace and `spec.selector`. |

## Selector and watches

The set finds its LeaderWorkerSet by `spec.selector`. The deployment puts the same labels on the LWS and on its
Pod template, for example `llm-d.ai/deployment` and `llm-d.ai/role`.

| Source | What matters |
|---|---|
| `leaderworkerset.x-k8s.io/v1` `LeaderWorkerSet` | every change |
| `Pod` with label `leaderworkerset.sigs.k8s.io/name` | create, delete, and an update that changes the phase, readiness, restart counts or labels |

The controller matches each object's labels against each set's selector, so a set sees only its own target and
Pods.

## Active ports

`llm-d.ai/active-ports` tells the [EPP](../routing.md) which serving ports on the Pod may take traffic. `Discover`
reports the parsed value, and the controller calls `SetActivePorts` only for a Pod whose value differs. LWS
writes the value the controller computes; it does not derive ports. The value is a sorted, comma-separated port
list, and an empty string closes the Pod. The Pod template sets the empty value, so a replacement Pod has no
endpoints until IRO admits its members. The patch uses the Pod's `resourceVersion`, so it never overwrites a
concurrent change, and a Pod whose UID no longer matches the call is left alone.

## RBAC

`enginegroupsets` get, list and watch; `enginegroupsets/status` get, update and patch; `leaderworkersets` get, list and watch; `pods` get, list, watch, patch and delete; `configmaps` get, list and watch; `leases` for `--leader-elect`; `events` create and patch. See `deploy/kubernetes/rbac.yaml`.

## Open decisions

1. **Restart policy.** Resetting one Pod needs `restartPolicy: None`. Under `RecreateGroupOnPodRestart`,
   `Reset` answers `ErrUnsupported`, and any container restart, including one from a probe, recreates the
   group: IRO waits and adopts it. Under `None`, LWS replaces only a deleted Pod, and kubelet restarts a
   crashed container in place. Either way IRO removes the lost member in place. A deleted Pod's replacement
   brings members that stay candidates until the engine can admit them (an engine that cannot grow never does),
   holding their GPU. An
   engine container restarted in place keeps the Pod's UID: its new members are never candidates, and the Pod
   is reset like any failed Pod (with an engine that cannot grow, kept as it is). Neither policy tolerates a probe that fails while a
   member is paused for recovery: see the engine's doc.
2. **Restart limits for IRO resets.** `restartBackoff` and `maxGroupRestarts` are on LWS `main`, not in
   v0.11.1. Check that a recreation IRO causes, by deleting the leader, is paced and counted like any other.
