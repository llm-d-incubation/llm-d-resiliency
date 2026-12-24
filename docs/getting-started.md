# Getting started

IRO reconciles `EngineGroupSet` objects in one namespace. A set enrols one workload object, found by its label
selector, and names the engine and the recovery policy to use.

1. Install the CRD once per cluster:

```sh
kubectl apply -f deploy/kubernetes/iro.llm-d.ai_enginegroupsets.yaml
```

2. Create the namespace, the RBAC and the policies ConfigMap:

```sh
kubectl apply -f deploy/kubernetes/rbac.yaml
kubectl apply -f deploy/kubernetes/policies.yaml
```

3. Label the workload object and its Pod template with the labels the set's selector names, and create the set:

```yaml
apiVersion: iro.llm-d.ai/v1alpha1
kind: EngineGroupSet
metadata:
  name: dsv4-decode
  namespace: llm-d
spec:
  workload: lws
  engine: vllm
  policy: default
  selector:
    matchLabels:
      llm-d.ai/deployment: deepseek_v4_serving
      llm-d.ai/role: decode
```

4. Run the manager with leader election in the same namespace, with `POD_NAMESPACE` set from `metadata.namespace`:

```sh
manager --leader-elect --enable-engine-ft --ft-policies=iro-ft-policies
```

The controller's flags and policy keys are in [configuration](components/controller.md#configuration). Each engine
and workload page lists its own flags.
