# Production readiness

**Status: release candidate. Tested on one kind cluster on one laptop. No production use yet.**
Run it in Observe mode first, then enforce on services that can be restarted without harm.

## What has been checked, and how

| Area | Evidence |
|---|---|
| Correctness of sizes and state machine | Unit and property tests ([policy](../operator/internal/policy), [machine](../operator/internal/machine)) |
| Memory safety and data races | ASan, UBSan, LSan, TSan, fuzzing, `go test -race` |
| Whole cycle on a real kubelet | [test/e2e](../test/e2e/e2e.py), including an operator killed mid-cycle |
| Faults | [bench/faults.py](../bench/faults.py), results in [performance.md](performance.md#faults) |
| Endurance and scale | [performance.md](performance.md) |

## What has not

- Any cloud provider, more than one node, amd64 benchmarks, or real traffic.
- Runs longer than hours. Slow leaks in the agent or operator would not have shown up.
- Services with thousands of threads or arenas, and huge heaps (hundreds of GiB), where a purge takes longer.
- cgroup v1, musl, swap, Windows, pod-level resources.
- An external security review.

## Checklist

- [ ] The workload uses jemalloc and starts with `libreclaim.so` preloaded in staging.
- [ ] You know the largest burst. `maxMemory` covers it with room to spare.
- [ ] Observe mode has run through at least one full traffic cycle, and `target` looks right.
- [ ] `limitPolicy` is `Fixed`, or bursts are known to build up over seconds.
- [ ] The node pool has room for pods to grow back. Reclaimed memory is not free memory if everyone needs it at once.
- [ ] Alerts exist for the metrics in [configuration.md](configuration.md#metrics).
- [ ] Someone knows how to stop it: set `mode: Observe`.

## Runbook

**A managed pod was OOM killed.** The operator has already restored its original size. Set the policy to `Observe`. If the policy
uses `Follow`, the burst was probably faster than the operator: switch to `Fixed`, or raise the headroom.

**Growth is blocked.** Check the node with `kubectl describe node`. Move something away or add a node. With `Fixed` the service keeps
working, but if the node runs out of memory the kernel prefers to kill pods that use more than they requested.

**The operator is down.** Pods keep their size. Nothing grows and nothing shrinks. After a crash a standby or a new pod takes over once the
leader's lease expires, about 15 seconds. With `Follow`, treat this as urgent.

**The API server is down.** Same as above. The operator restarts if it loses its lease and resumes from the saved status.

**Stop everything now.**

```bash
kubectl get reclaimpolicies -A -o name | xargs -n1 kubectl patch --type=merge -p '{"spec":{"mode":"Observe"}}'
```

(Add `-n NAMESPACE` if your policies are not in the current namespace.)

## Limits by design

- About 2,000 pods per policy: their state is one Kubernetes object, which may not exceed 1.5 MB.
- One active operator per cluster. Sampling cost grows with the number of pods; raise `syncPeriod` for large fleets.
- Reclaimed memory only saves money if something uses the freed room: more pods per node, or fewer nodes.
