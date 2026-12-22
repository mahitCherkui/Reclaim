# Installation

## Requirements

| | Tested | Notes |
|---|---|---|
| Kubernetes | 1.37.0 (kind) | In-place resize is stable since 1.35. Lowering a memory limit needs 1.34 or later. The chart requires 1.35 |
| Node | Linux 6.8, cgroup v2, arm64 | cgroup v1 is not supported |
| Allocator | jemalloc 5.3.0 and 5.3.1 | Dynamically linked, or static with its symbols exported (as in the official Redis image) |
| C library | glibc 2.35 or later | musl (Alpine) images are not supported |

amd64 is built and tested only in CI, not by the benchmarks. No images are published yet, so you build them.

## Try it on your computer

You need Docker, [kind](https://kind.sigs.k8s.io), kubectl, Go and Python 3.

```bash
make demo
```

This builds everything, creates a kind cluster, installs Reclaim, Prometheus and Grafana, and starts a bursting service.
Open <http://localhost:3000/d/reclaim>. Remove it with `make demo-down` and `make cluster-down`.

## Install in a cluster

1. Build the images and push them to a registry your cluster can reach.

   ```bash
   make images
   ```

2. Install the chart. List every namespace that will run agents; each gets a copy of the agent certificate.

   ```bash
   helm install reclaim deploy/helm/reclaim -n reclaim-system --create-namespace --set image.repository=REGISTRY/reclaim-operator --set image.tag=TAG --set 'agentTLS.agentNamespaces={shop,search}'
   ```

3. Add Reclaim to a workload. Copy the parts marked `(reclaim)` in [burstd.yaml](../deploy/examples/burstd.yaml): an init container,
   the sidecar, one environment variable and two volumes. The two containers must share a user or an `fsGroup`.

4. Create a policy in Observe mode ([example](../deploy/examples/policy-observe.yaml)) and check that the pod is managed:

   ```bash
   kubectl get reclaimpolicies -A
   ```

5. After a few days compare `target` with `request` in the policy's status, then set `mode: Enforce`.

If you use GitOps: Helm's `lookup` returns nothing when a chart is only rendered, so certificates would be regenerated each time.
Set `agentTLS.generate=false` and create the two secrets yourself, for example with cert-manager.

## Upgrade

`helm upgrade` keeps the certificates. Helm does not upgrade CRDs, so apply them first:

```bash
kubectl apply -f deploy/helm/reclaim/crds/
```

While the operator restarts, pods keep their current size and nothing grows them. With `Fixed` that is harmless.
With `Follow`, set policies to `Observe` first, or run two replicas so that a standby takes over.

## Uninstall and roll back

Delete the policies **first**. The operator then gives each pod its original memory back.

```bash
kubectl delete reclaimpolicies --all -A
```

```bash
helm uninstall reclaim -n reclaim-system
```

```bash
kubectl delete crd reclaimpolicies.reclaim.dev
```

To stop Reclaim quickly without uninstalling, set `mode: Observe`. It restores every pod too. If the operator is already gone, a policy's
deletion waits for its finalizer. Restart the workloads (new pods start at the size in their template) and then remove the finalizer:

```bash
kubectl patch reclaimpolicy NAME --type=merge -p '{"metadata":{"finalizers":null}}'
```
