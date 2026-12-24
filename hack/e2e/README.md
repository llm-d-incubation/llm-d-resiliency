# End-to-end deployment

The real-cluster stack for fault-injection testing: a LeaderWorkerSet holding one vLLM group with fault
tolerance enabled, an EngineGroupSet that enrols it, and IRO watching that set.

| File | What it is |
|---|---|
| `lws.yaml` | the LWS and the engine Pod |
| `iro.yaml` | IRO, its ServiceAccount, Role and RoleBinding, the policies ConfigMap and the EngineGroupSet |
| `deploy/kubernetes/iro.llm-d.ai_enginegroupsets.yaml` | the `EngineGroupSet` CRD, installed cluster-wide once |

## Variables

Both files are rendered with `envsubst`; a variable with no default must be set:

| Variable | Used by | Required | Default | Meaning |
|---|---|---|---|---|
| `NAMESPACE` | both | yes | | namespace of the LWS, the policies ConfigMap, the EngineGroupSet and IRO |
| `VLLM_IMAGE` | lws | yes | | vLLM image with the fault-tolerance API |
| `IRO_IMAGE` | iro | yes | | operator image |
| `LWS_NAME` | both | no | `dsv2lite` | LeaderWorkerSet name and Pod prefix; also the EngineGroupSet name and selector value |
| `RANKS` | both | no | `4` | data parallel ranks, one GPU each |
| `API_PORT` | both | no | `8000` | first rank's HTTP port; rank `i` listens on this port plus `i` |
| `RPC_PORT` | lws | no | `5555` | data parallel RPC port |
| `MODEL` | lws | no | `deepseek-ai/DeepSeek-V2-Lite` | Hugging Face model id |
| `IMAGE_PULL_SECRET` | lws | no | `ghcr-pull-secret` | secret holding registry credentials |
| `MODEL_CACHE_PVC` | lws | no | `model-cache-pvc` | claim that holds the weights between Pod recreations |
| `SRIOV_NETWORK` | lws | no | `default/compute-p1v0` | network-attachment-definition for the RDMA VF |
| `GPU_RESOURCE` | lws | no | `nvidia.com/gpu` | GPU resource name |
| `RDMA_RESOURCE` | lws | no | `rdma/roce_gdr` | RDMA resource name |
| `SRIOV_RESOURCE` | lws | no | `openshift.io/p1_sriov_nodepolicy` | SR-IOV VF resource name |

## Apply

Install the CRD once per cluster:

```sh
kubectl --context "$CTX" apply -f deploy/kubernetes/iro.llm-d.ai_enginegroupsets.yaml
```

Set the variables, then render and apply. `envsubst` writes an empty string for a variable that is not
exported, so the defaults from the table are exported before rendering:

```sh
export CTX=...   # kubectl context

export LWS_NAME="${LWS_NAME:-dsv2lite}"
export RANKS="${RANKS:-4}"
export API_PORT="${API_PORT:-8000}"
export RPC_PORT="${RPC_PORT:-5555}"
export MODEL="${MODEL:-deepseek-ai/DeepSeek-V2-Lite}"
export IMAGE_PULL_SECRET="${IMAGE_PULL_SECRET:-ghcr-pull-secret}"
export MODEL_CACHE_PVC="${MODEL_CACHE_PVC:-model-cache-pvc}"
export SRIOV_NETWORK="${SRIOV_NETWORK:-default/compute-p1v0}"
export GPU_RESOURCE="${GPU_RESOURCE:-nvidia.com/gpu}"
export RDMA_RESOURCE="${RDMA_RESOURCE:-rdma/roce_gdr}"
export SRIOV_RESOURCE="${SRIOV_RESOURCE:-openshift.io/p1_sriov_nodepolicy}"

envsubst '${NAMESPACE} ${VLLM_IMAGE} ${LWS_NAME} ${RANKS} ${API_PORT} ${RPC_PORT} ${MODEL} ${IMAGE_PULL_SECRET} ${MODEL_CACHE_PVC} ${SRIOV_NETWORK} ${GPU_RESOURCE} ${RDMA_RESOURCE} ${SRIOV_RESOURCE}' \
  < hack/e2e/lws.yaml | kubectl --context "$CTX" apply -f -
envsubst '${NAMESPACE} ${IRO_IMAGE} ${LWS_NAME} ${RANKS} ${API_PORT}' \
  < hack/e2e/iro.yaml | kubectl --context "$CTX" apply -f -
```

`NAMESPACE`, `VLLM_IMAGE` and `IRO_IMAGE` have no default and stay required.

Keep the allowlist as written. The container command in `lws.yaml` contains shell variables of its own
(`${i}`, `${RAILS:+$RAILS,}`, `${LWS_LEADER_ADDRESS}`), which a bare `envsubst` would replace.

The EngineGroupSet names the LeaderWorkerSet through its selector labels (`llm-d.ai/deployment` and
`llm-d.ai/role: decode`), so the LWS carries the same labels on its metadata and on the Pod template. The set
resolves the selector to the LWS once the LWS exists.

Each IRO Deployment passes `--leader-election-id=iro-${LWS_NAME}` and sets `POD_NAMESPACE` from
`metadata.namespace`, so operators that watch different namespaces and sets hold different leases and caches.

## Prerequisites

- The namespace exists, holding the image pull secret and the model cache claim named by `IMAGE_PULL_SECRET`
  and `MODEL_CACHE_PVC`.
- The `EngineGroupSet` CRD is installed.
- The LeaderWorkerSet controller is installed cluster-wide.
- One node has `RANKS` GPUs, one device from `RDMA_RESOURCE` and one from `SRIOV_RESOURCE` free.
- The SR-IOV device plugin advertises those resources, and `SRIOV_NETWORK` names a
  network-attachment-definition in the namespace.
- `VLLM_IMAGE` serves the fault-tolerance API (`/v1/fault_tolerance/status`); `IRO_IMAGE` is the operator built
  from this repository.

## What it creates

| Object | Name | Notes |
|---|---|---|
| CustomResourceDefinition | `enginegroupsets.iro.llm-d.ai` | cluster-scoped, installed once |
| LeaderWorkerSet | `LWS_NAME` | one Pod, `LWS_NAME-0`, running `RANKS` vLLM servers; labeled `llm-d.ai/deployment=LWS_NAME`, `llm-d.ai/role=decode` |
| ConfigMap | `iro-ft-policies` | the recovery policy, key `default` |
| EngineGroupSet | `LWS_NAME` | enrols the LWS by selector with policy `default` |
| Deployment, ServiceAccount, Role, RoleBinding | `iro` | in `NAMESPACE`, leader-elected |

IRO and the LWS share the namespace. IRO derives the members from `RANKS` and `API_PORT`: rank `n` of the Pod
at index `i` is `dp<i*RANKS+n>` at `pod-ip:API_PORT+n`. Use the same `NAMESPACE`, `LWS_NAME`, `RANKS` and
`API_PORT` in both files.

The IRO objects are named `iro`. Two groups in one namespace need those names changed, or separate namespaces.

If the engine Pod has extra containers, add `--lws-engine-containers` to IRO's args naming the containers that
run the engine. By default every container counts, and a restart of any of them changes the Pod's identity.

## Wait for the group

```sh
kubectl --context "$CTX" -n "$NAMESPACE" get enginegroupset "$LWS_NAME" \
  -o jsonpath='{.status.groups[0].phase}{"\n"}{range .status.groups[0].members[*]}{.id} {.state}{"\n"}{end}'
```

The group is ready when `phase` is `serving`, every member is `admitted`, and the `Degraded` condition is `False`
with reason `Full`. IRO's log is at `kubectl --context "$CTX" -n "$NAMESPACE" logs deploy/iro`.

## Remove

```sh
kubectl --context "$CTX" -n "$NAMESPACE" delete leaderworkerset "$LWS_NAME"
kubectl --context "$CTX" -n "$NAMESPACE" delete enginegroupset "$LWS_NAME" \
  configmap/iro-ft-policies deployment/iro serviceaccount/iro role/iro rolebinding/iro
```

Deleting the LeaderWorkerSet removes its Pod; the EngineGroupSet reports no target until the LeaderWorkerSet is
applied again. The CRD stays until removed with `kubectl delete crd enginegroupsets.iro.llm-d.ai`.
