# Production readiness

**Status: release candidate. Tested on kind clusters on one laptop. No production use yet.**
Run it in Observe mode first, then enforce on services that can be restarted without harm.

## What has been checked, and how

| Area | Evidence |
|---|---|
| Correctness of sizes and state machine | Unit and property tests ([policy](../operator/internal/policy), [machine](../operator/internal/machine)) |
| Memory safety and data races | ASan, UBSan, LSan, TSan, fuzzing, `go test -race` |
| Whole cycle on a real kubelet | [test/e2e](../test/e2e/e2e.py), including an operator killed mid-cycle |
| Faults | [bench/faults.py](../bench/faults.py), results in [performance.md](performance.md#faults) |
| Endurance and scale | [performance.md](performance.md) |
| Several nodes: standby operator, lost node, full nodes | [nodes.py](../test/e2e/nodes.py), results in [performance.md](performance.md#several-nodes) |
| Uninstalling, a forgotten CRD, a crashing sidecar | [lifecycle.py](../test/e2e/lifecycle.py): new pods start after the chart is gone, the operator says that the CRD is old, and a client of the Service notices no crash |
| Alerts | Rule tests with `promtool` for all ten. One was also made to fire in a running Prometheus. The `PrometheusRule` object was rendered, not tried with the Prometheus operator |

## What has not

- Any cloud provider, nodes on separate machines, amd64 benchmarks, or real traffic.
- Runs longer than hours. Slow leaks in the agent or operator would not have shown up.
- Services with thousands of threads or arenas, and huge heaps (hundreds of GiB), where a purge takes longer.
- cgroup v1, musl, Windows, pod-level resources. Containers that swap are recognized and left alone.
- Two controllers that both resize the same pod all the time.
- An external security review.

## Checklist

- [ ] The workload uses jemalloc and starts with `libreclaim.so` preloaded in staging.
- [ ] You know the largest burst. `maxMemory` covers it with room to spare.
- [ ] Observe mode has run through at least one full traffic cycle, and `target` looks right.
- [ ] `limitPolicy` is `Fixed`, or bursts are known to build up over seconds.
- [ ] The node pool has room for pods to grow back. Reclaimed memory is not free memory if everyone needs it at once: in [our test](performance.md#several-nodes) overfilled nodes killed pods.
- [ ] `maxNodeSavingsPercent` fits how many pods burst together. It [limits](configuration.md#limit-per-node) how far a node can be overfilled. The default is 15.
- [ ] The [alerts](installation.md#alerts) are loaded and reach someone.
- [ ] Someone knows how to [stop it](#stop-everything-now).

## Runbook

**`ReclaimPodOOMKilled`: a managed pod was OOM killed.** The operator has already restored its original size. Set the policy to `Observe`. If the policy
uses `Follow`, the burst was probably faster than the operator: switch to `Fixed`, or raise the headroom.
If the container was below its own limit, the node was full: see the next point.

**`ReclaimGrowthBlocked`: a pod waits for memory.** Check the node with `kubectl describe node`. Move something away or add a node. With `Fixed` the service keeps
working, but if the node runs out of memory the kernel prefers to kill pods that use more than they requested.

**`ReclaimHasNoLeader`: the operator is down.** Pods keep their size. Nothing grows and nothing shrinks. After a crash a standby or a new pod takes over once the
leader's lease expires, about 15 seconds. With `Follow`, treat this as urgent.

**`ReclaimAgentDown`: a sidecar does not answer.** The pod has its original size back. See [Is the library loaded?](troubleshooting.md#is-the-library-loaded)

**`ReclaimShrinksFail`: most shrinks fail.** Nothing is at risk, but little is saved. The `result` label says why, and [troubleshooting](troubleshooting.md) what to do.

**`ReclaimReconcileErrors`: the operator keeps failing.** Read its log. After an upgrade, check that the CRD and the role were updated.

**The API server is down.** Same as when the operator is down. The operator restarts if it loses its lease and resumes from the saved status.

**`ReclaimPodEvicted`: the kubelet evicted a managed pod.** The node ran out of memory, and pods above their request go first. Lower `maxNodeSavingsPercent`. A replacement starts at its
original size.

**`ReclaimRestoreFails`: pods do not get their original size back.** The condition `RestoreFailed` says which. Their node is full: move something away, or delete the pods, whose replacements start
at the original size. Deleting a policy gives up after a minute of trying, so that it cannot hang forever, and leaves an event.

**`ReclaimObjectiveUnknown`: a guard cannot be read.** Nothing shrinks. Try the query in Prometheus and check `prometheusURL`.

**`ReclaimPossibleLeak`: a service keeps growing.** A hint, not a finding. Compare with a heap profile before you call it a leak.

### Stop everything now

No shrink anywhere, whatever the policies say. Pods can still grow:

```bash
helm upgrade reclaim deploy/helm/reclaim -n reclaim-system --reuse-values --set paused=true
```

Give all pods their original size back as well. This deletes the policies, so save them first, and stop any GitOps tool that would create them again:

```bash
kubectl get reclaimpolicies -A -o yaml > policies.yaml
```

```bash
kubectl delete reclaimpolicies --all -A
```

### Go back to an older version

1. Delete the policies and wait until they are gone, so that no pod is small during the change. An older operator does not know everything that a newer one saved. A plain rollback also
   undoes `paused=true`.
2. Look up the revision, then go back to it:

```bash
helm history reclaim -n reclaim-system
```

```bash
helm rollback reclaim REVISION -n reclaim-system
```

Helm leaves the CRD as it is, which is fine: an older operator ignores fields it does not know.

## Limits by design

- **The sidecar counts for the pod's readiness,** as Kubernetes does for every sidecar. If its container is not running, the pod gets no traffic from its Service, even if the service in it is fine. So the agent restarts itself inside the container
  after a crash, and waits for missing certificates instead of exiting. What remains: its image cannot be pulled, or the container runs out of its memory limit as a whole.
- A container that restarts while its request is small gets a higher `oom_score_adj`, which Kubernetes derives from the request. On a full node the kernel then picks it earlier.
- Node memory pressure only stops shrinks if the limit per node is on. Without it the operator does not read nodes.
- 1,000 pods per policy: their state is one Kubernetes object, which may not exceed 1.5 MB. The operator leaves further pods alone and says so in the condition `Ready`.
- A sidecar per pod: 16 MiB reserved and a few millicores. For small pods that is more than Reclaim can save.
- One active operator per cluster. Sampling cost grows with the number of pods; raise `syncPeriod` for large fleets.
- Reclaimed memory only saves money if something uses the freed room: more pods per node, or fewer nodes.
