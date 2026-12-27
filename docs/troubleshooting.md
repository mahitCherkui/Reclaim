# Troubleshooting

Start with the policy. Every pod has a phase, a reason and often a message.

```bash
kubectl get reclaimpolicy NAME -o yaml
```

```bash
kubectl get events --field-selector reportingComponent=reclaim-operator
```

| What you see | Cause | What to do |
|---|---|---|
| `the agent does not answer` | Sidecar missing or not ready, library not loaded, no jemalloc, wrong certificate, or a NetworkPolicy blocks port 9443 | Check the sidecar's logs, then the next section |
| Condition `Ready` is false, `CRDOutdated` | The operator is newer than the ReclaimPolicy CRD. Helm does not update CRDs | [Apply it](installation.md#upgrade). The operator then goes on by itself |
| A pod stays in `ContainerCreating`, `secret "reclaim-agent-tls" not found` | Its namespace is not in `agentTLS.agentNamespaces`, or the secret was deleted while workloads still have the sidecar | Add the namespace, or roll out the workload without the sidecar |
| `Refused` / `QoSWouldChange` | A Guaranteed pod with `Fixed` | Use `limitPolicy: Follow` |
| `Refused` / `RestartRequired` | `resizePolicy` for memory is `RestartContainer` | Set it to `NotRequired` |
| `Refused` / `ManagedByVPA` | A VPA with a mode other than `Off` targets the workload | Pick one of the two |
| `Refused` / `ConflictingPolicy` | An older policy selects the pod | Narrow one selector |
| `Refused` / `PodLevelResources` | The pod sets `spec.resources` | Not supported |
| `Refused` / `ConflictingHPA` | An HPA scales the workload on memory utilization, which is measured against the request | Scale on CPU or an absolute value instead |
| `Refused` / `LimitBelowMinimum` | The container's limit is below `minMemory` | Lower `minMemory` |
| `UsageAboveTarget` | Even a perfect purge would not free enough: live data, fragments, or page cache with `limitPolicy: Follow` | Normal. It looks again with every reading, and with a longer wait after a purge that freed too little |
| `PageCacheInUse` | The kernel lists page cache of the service as active (`active_file`), so as used. Kubernetes counts it too when it picks pods to evict | Normal. The request covers it |
| `Refused` / `NoMemoryLimit` | `limitPolicy: Follow` on a container without a memory limit. Kubernetes would not allow removing the limit again | Use `Fixed`, or set a limit |
| Condition `Ready` is false, `InvalidSelector` | The policy's selector cannot be read | Correct it. Its pods got their original size back |
| Phase `Restoring`, `RestorePending`, `ResizeDeferred` | The pod was offered its original size, and the kubelet has not applied it yet, usually because the node is full | Free the node |
| `GrowthRejected` | The API server refuses the larger request: a ResourceQuota, LimitRange or admission webhook | The message and the event say which. With `Fixed` the pod can still use memory up to its limit |
| `ObjectiveMissed`, `ObjectiveUnknown` | The policy's `guard` is above its maximum, or its query gives no single number | See `status.guard`. Try the query in Prometheus |
| `NodeUnderPressure` | The node reports `MemoryPressure` | Free the node. Growth goes on, shrinks wait |
| Savings are smaller than expected on nodes with transparent hugepages set to `always`, or with `thp:always` in `MALLOC_CONF` | A purge cannot return parts of a hugepage as well: about 23 MiB stayed behind in [our test](performance.md#transparent-hugepages) | Use `madvise` on the node, or leave `thp` at its default |
| `Swapping` | The container has memory in swap, so usage says too little | Not supported |
| `Paused` | The policy, the pod's annotation or the whole operator is paused | Remove the pause |
| Condition `RestoreFailed` | A pod could not get its original size back, usually because the node is full | Free the node, or delete the pod: its replacement starts at the original size |
| `Backoff` / `ResizeTimeout`, `ResizeError` | The kubelet did not apply a smaller limit, usually because usage rose again | Normal if rare. If constant, raise `headroomPercent` |
| `GrowthBlocked` is true | The node has no room for the larger request | Free the node. With `Fixed` the pod can still use memory up to its limit |
| Never shrinks, phase `Stable` | The window still remembers a peak, or the saving is below `minShrinkPercent` | Compare `target` with `request`, or ask `reclaimctl explain` |
| `inject` says it found nothing | No Deployment, StatefulSet, DaemonSet, ReplicaSet or Pod in the input, or `-name` or `-container` matches none | Check the names |
| `NodeSavingsLimit` | The pods on this node have freed all that `maxNodeSavingsPercent` allows | Nothing is wrong. Raise the [limit](configuration.md#limit-per-node) if you accept more risk |
| Shrinks more and more rarely | Oscillation protection: `regrowths` in the status is above 0 | Raise `window` or `minMemory`. If bursts come about two cooldowns apart, a shorter `cooldown` [helps too](performance.md#reading-the-results) |

## Is the library loaded?

The socket directory should hold one socket per process with jemalloc:

```bash
kubectl exec POD -c reclaim-agent -- ls -l /run/reclaim
```

No socket means one of these: `LD_PRELOAD` has a wrong path, the binary is static, the image uses musl, jemalloc is missing, or
its symbols are not exported. `Permission denied` in the sidecar's log means the containers share neither a user nor an `fsGroup`.

## Why is a pod not shrinking?

```bash
go run -C operator ./cmd/reclaimctl -n NAMESPACE status
```

`reclaimctl explain` in place of `status` shows the last decision for each pod and the numbers behind it. `status` shows each pod's original size, current request and target, what is saved, and what it is waiting for: a cooldown, the CPU budget, a
pause, or a problem. With `mode: Observe` it shows what could be saved.

## Ask the agent directly

`reclaimctl` is in the operator image. It needs the operator's certificate.

```bash
go run -C operator ./cmd/reclaimctl -addr localhost:9443 -tls-dir "$PWD/certs" stats
```

Commands: `stats`, `purge`, `watch [MiB]`, `bench [n]`.
