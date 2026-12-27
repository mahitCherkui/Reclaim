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

3. Build `reclaimctl` and [add Reclaim to a workload](#add-reclaim-to-a-workload):

   ```bash
   go build -C operator -o ../bin/ ./cmd/reclaimctl
   ```

   ```bash
   bin/reclaimctl inject -image REGISTRY/reclaim-agentd:TAG -f web.yaml | kubectl apply -f -
   ```

4. Create a policy in Observe mode ([example](../deploy/examples/policy-observe.yaml)) and check that the pod is managed:

   ```bash
   kubectl get reclaimpolicies -A
   ```

5. After a few days compare `target` with `request` in the policy's status, then set `mode: Enforce`.

If you use GitOps: Helm's `lookup` returns nothing when a chart is only rendered, so certificates would be regenerated each time.
Set `agentTLS.generate=false` and create the two secrets yourself, for example with cert-manager.

## Add Reclaim to a workload

`reclaimctl inject` reads manifests and writes them back with the library and the sidecar added. It needs no cluster and changes no file. It handles
Deployments, StatefulSets, DaemonSets, ReplicaSets and Pods, and passes everything else on unchanged. Notes go to standard error. If one workload cannot
be managed, it says why and writes nothing at all.

| Flag | Meaning |
|---|---|
| `-image` | The agent's image. Required |
| `-f` | File to read. Without it, standard input |
| `-container` | Container to manage. Needed if a pod has several |
| `-name` | Change only this workload |
| `-port` | Port of the sidecar if 9443 is taken. Set the same `agentPort` in the policy |

**Read what it says about users.** Only the service's user and group may open the library's socket. `inject` uses the pod's `fsGroup` if there is one, and
otherwise runs the sidecar as the service's `runAsUser`. If the user is root or not in the manifest, it sets an `fsGroup`. Kubernetes then changes the group of the files in the pod's volumes, which can
take long for large ones. Setting `runAsUser` avoids that.

A pod in the QoS class Guaranteed becomes Burstable, because the sidecar's request is below its limit. If the workload already sets `LD_PRELOAD`, for
example to load jemalloc, the library is added to it. The YAML of a changed workload loses its comments.

With Helm, use it as a post-renderer, which changes a chart's output without changing the chart:

```bash
helm upgrade --install web ./chart --post-renderer bin/reclaimctl --post-renderer-args inject --post-renderer-args -image=REGISTRY/reclaim-agentd:TAG
```

Every workload in the chart gets the sidecar unless you add `--post-renderer-args -name=web`.

To do it by hand, copy the parts marked `(reclaim)` in [burstd.yaml](../deploy/examples/burstd.yaml): an init container, the sidecar, one environment
variable and three volumes.

## Alerts

The rules are in [alerts.yaml](../deploy/helm/reclaim/alerts.yaml). With the Prometheus operator, let the chart create them:

```bash
helm upgrade reclaim deploy/helm/reclaim -n reclaim-system --reuse-values --set metrics.serviceMonitor=true --set metrics.prometheusRule=true
```

Many installations only pick up objects with a certain label. Add it with `--set metrics.labels.release=prometheus`. With plain Prometheus, load the file with `rule_files`.
What each alert means and what to do is in the [runbook](production-readiness.md#runbook).

## Upgrade

`helm upgrade` keeps the certificates. Helm does not upgrade CRDs, so apply them first:

```bash
kubectl apply -f deploy/helm/reclaim/crds/
```

If you forget this and a new field is missing, the operator refuses to shrink, sets the policy's condition `Ready` to false with the reason `CRDOutdated`, and goes on by itself once the CRD is applied.

**Sidecars are part of your workloads, not of the chart.** The operator and older sidecars understand each other, so there is no hurry. To update them, run `reclaimctl inject` with the new image, on the original
manifests or on the injected ones: on those it only changes the image. The pods then restart like in any rollout.

With `--reuse-values` Helm also keeps the old chart's values and does not know new ones, such as `maxNodeSavingsPercent` or `paused`. Use `--reset-then-reuse-values` to get them.

While the operator restarts, pods keep their current size and nothing grows them. With `Fixed` that is harmless.
With the default two replicas a standby takes over within seconds. With one replica and `Follow`, set policies to `Observe` first.

## Uninstall and roll back

The order matters. `test/e2e/lifecycle.py` does the first two steps on a real cluster.

1. Delete the policies. The operator then gives each pod its original memory back. If a GitOps tool manages them, stop it first, or it creates them again.

   ```bash
   kubectl delete reclaimpolicies --all -A
   ```

2. Uninstall the chart. Services with a sidecar go on, and can restart.

   ```bash
   helm uninstall reclaim -n reclaim-system
   ```

3. Roll out your workloads without the sidecar, from the manifests you had before `inject`.
4. Only now delete the certificates, in every namespace that ran agents. Helm keeps them on purpose: a pod with the sidecar cannot start without the secret it mounts.

   ```bash
   kubectl delete secret reclaim-agent-tls -n NAMESPACE
   ```

   ```bash
   kubectl delete crd reclaimpolicies.reclaim.dev
   ```

To stop Reclaim quickly without uninstalling, set `mode: Observe`. It restores every pod too. If the operator is already gone, a policy's
deletion waits for its finalizer. Restart the workloads (new pods start at the size in their template) and then remove the finalizer:

```bash
kubectl patch reclaimpolicy NAME --type=merge -p '{"metadata":{"finalizers":null}}'
```
