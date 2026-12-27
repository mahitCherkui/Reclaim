# Configuration

## ReclaimPolicy

| Field | Default | Meaning |
|---|---|---|
| `selector` | required | Pods in the policy's namespace. An empty selector is rejected |
| `containerName` | required | The container to resize. Cannot be changed later |
| `mode` | `Observe` | `Observe` only reports. `Enforce` purges and resizes |
| `limitPolicy` | `Fixed` | `Fixed` moves the request only and leaves the container's own limit alone. `Follow` (experimental) keeps limit = request, up to the original limit. [Which one?](design.md#request-or-limit) |
| `minMemory`, `maxMemory` | required | Bounds for the request. With `Fixed` a request also never exceeds the container's limit, so growth ends there |
| `headroomPercent` | 20 | Kept free above the highest need in the window |
| `growAtPercent` | 80 | Usage at this share of the request triggers growth. Checked every 250 ms, or every 50 ms with `Follow`. With `Fixed`, page cache that the kernel can drop (`inactive_file`) does not count. What it lists as active does |
| `minShrinkPercent` | 10 | Smaller reductions are not worth a resize |
| `window` | `5m` | From `1s` to `24h`. How long a peak keeps the pod large. For 10 to 20 windows it still decides how far the next growth goes |
| `cooldown` | `2m` | Wait after any resize before the next shrink. At least `5s` |
| `resizeTimeout` | `60s` | At least `5s`. A shrink not applied by then is undone |
| `agentTimeout` | `30s` | At least `5s`. Silence after which a shrunk pod gets its memory back |
| `maxConcurrentShrinks` | 1 | Pods of this policy that may shrink at the same time |
| `cpuBudgetPercent` | 0 (off) | Estimated CPU that shrinking may cost, as a share of what the service uses. A target, not a guarantee. [How it works](#cpu-budget) |
| `paused` | `false` | Stops new shrinks; pods keep their size and still grow. The pod annotation `reclaim.dev/paused: "true"` does it for one pod |
| `strategy` | `Reactive` | `Learned` also learns from each pod's past when to shrink. [How it works](#learned-strategy) |
| `breakEven` | `cooldown` | Only for `Learned`. How long memory must stay unused for giving it back to pay off |
| `guard` | none | Stops shrinking while the service misses an objective. [How it works](#guard) |
| `agentPort` | 9443 | Port of the sidecar |

A policy manages at most 1,000 pods. With more, its condition `Ready` says `TooManyPods`; split them between several policies.

**Services that live from page cache.** Reclaim asks the kernel which cache is in use, as Kubernetes does for evictions. Newer kernels with the multi-generational LRU list files as inactive
until memory runs short, even if they are read all the time. The request then does not cover them, and on a full node they are dropped first. Set `minMemory` high enough for the files such a service needs.

**Choosing a window.** Make it longer than the usual gap between bursts if you want to stay large between them, and shorter if you
want to shrink between them. A pod that shrinks and grows every few minutes costs API calls and gains little.

### CPU budget

Watching costs little. Giving memory back costs more, and most of that comes later, when the service has to fault the memory in again. A
service that bursts every few seconds pays this over and over for little gain.

With `cpuBudgetPercent: 2` a shrink must pay for itself before the next one may start: if it cost 0.1 s of CPU and the service uses half a core, 2% of
that is 0.01 cores, so the next shrink waits 10 s. That is in addition to `window` and `cooldown`. The library
measures the cost on the machine it runs on: the CPU of the purge, and the price of a page fault times the pages given back. The second part assumes that
all of the memory will be needed again, and that the machine is not overloaded. At least 1 millicore is always allowed, because 2% of an idle service
would be nothing, and idle services waste the most memory. The budget does not cover watching.

**Treat it as a dial, not a guarantee.** In [our test](performance.md#cpu-budget) the service's real extra CPU stayed above the budget, because the estimate leaves out
part of what a service pays when its memory comes back. A lower number did mean fewer shrinks, less CPU and less memory saved. With the default `window` and `cooldown`
you probably do not need it. Use it for a service that bursts every few seconds or minutes with timings set shorter than the defaults.

### Learned strategy

`strategy: Learned` replaces the fixed wait. It remembers how long each pod's quiet periods lasted and shrinks as soon as the present one looks long enough
to pay off, and it raises the request shortly before a burst that has come regularly so far. Until it has seen a few quiet periods it behaves like `Reactive`.
`headroomPercent` and all limits stay in force. Try it on services with a rhythm. For random traffic it changes little:
[measured](performance.md#learned-strategy), [why](decisions/0010-learned-strategy.md). With `Follow` only the growth ahead is used.

### Guard

```yaml
guard:
  query: histogram_quantile(0.99, sum(rate(http_request_seconds_bucket{app="web"}[5m])) by (le))
  max: 250m   # 0.25 seconds
```

The query must return one number. If it is above `max` twice in a row, all pods of the policy get their original size back and nothing shrinks for 5 minutes, or longer
each time it happens again soon. If the query fails, nothing new shrinks. No traffic (`NaN`) is fine. It needs `prometheusURL` in the chart.
It cannot know whether Reclaim caused the miss.

### What if

`reclaimctl simulate` answers questions about a recorded trace without touching a cluster: other headroom, twice the traffic, a slower operator. `reclaimctl explain`
shows the last decision for each pod and what it was based on. The difference between the two matters: `explain` reports what was observed, `simulate` a model
that is [checked against real runs](simulation.md).

**`Follow`** needs more care: `headroomPercent: 50` or more, `growAtPercent: 60`, and bursts that build up over seconds.

## Sidecar (`reclaim-agentd`)

| Variable | Default | Meaning |
|---|---|---|
| `RECLAIM_TLS_DIR` | none | Directory with `ca.crt`, `tls.crt`, `tls.key` |
| `RECLAIM_CLIENT_NAME` | `reclaim-operator` | Common name the caller's certificate must have |
| `RECLAIM_INSECURE` | none | `1` turns TLS off. Tests only |
| `RECLAIM_LISTEN` | `0.0.0.0:9443` | Listen address |
| `RECLAIM_MIN_PURGE_INTERVAL_MS` | 5000 | Purges closer together are refused |

## Library (`libreclaim.so`)

| Variable | Default | Meaning |
|---|---|---|
| `LD_PRELOAD` | | Path to the library |
| `RECLAIM_SOCKET_DIR` | `/run/reclaim` | Where each process puts its socket |
| `RECLAIM_DISABLE` | none | `1` loads the library without starting it |

## Chart

See the comments in [values.yaml](../deploy/helm/reclaim/values.yaml). Helm refuses values it does not know, so a misspelled one does not pass unnoticed.

**One release per cluster is the normal case.** Several work if each has its own `watchNamespace` and no two watch the same one. They do not know of each other: divide `maxNodeSavingsPercent` between them, because each counts only its own pods.

### Limit per node

`maxNodeSavingsPercent` limits what all policies together free on one node, in percent of the memory the node can give to pods. It is the most that can be missing if every
pod there needs its original request at once. The default is 15. 0 sets no limit.

```bash
helm upgrade reclaim deploy/helm/reclaim -n reclaim-system --reuse-values --set maxNodeSavingsPercent=25
```

- **Choosing it.** Raise it when you know that few pods burst together. The default comes from one test with one pod size, not from many clusters. See [what it cost and saved in a test](performance.md#limit-per-node).
- A pod that waits for it shows `NodeSavingsLimit` in `reclaimctl status`. Its size stays, and growth is never held back.
- Lowering it does not grow pods that are already small. It only stops new shrinks until enough of them have grown.
- `Observe` mode ignores it, so the savings it reports can be higher than what `Enforce` reaches.
- **A limit that follows the pods.** `nodeSavingsCeilingPercent` raises the limit, up to that value, on nodes whose pods were never seen to peak together for `nodeHistory`. A first joint burst can then still overfill the node. Off by default. [Reasoning](decisions/0011-learned-node-limit.md).
- A node under `MemoryPressure` shrinks nothing, because the kubelet evicts pods by how far they are above their request.
- It counts requests. Pods that use more than their original request can still fill up a node.

### Stopping everything

`--set paused=true` stops every shrink in the cluster, whatever the policies say. Pods can still grow. To give all pods their original size at once, delete the policies
(`kubectl delete reclaimpolicies --all -A`).

## Together with other controllers

| Controller | What happens |
|---|---|
| Vertical Pod Autoscaler | Pods it may resize are refused (`ManagedByVPA`). A VPA in mode `Off`, or one that leaves this container's memory alone, is fine |
| Horizontal Pod Autoscaler | One that scales on memory *utilization* is refused (`ConflictingHPA`): utilization is measured against the request, so each shrink would add replicas. CPU, absolute values and other metrics are fine |
| ResourceQuota | It counts the present request. If other pods take the room meanwhile, growth is refused (`GrowthRejected`). Leave room in the quota for the original sizes |
| LimitRange | Its minimum applies to resizes. Below it the pod reports the rejection. Keep `minMemory` above it |
| Another policy | The first policy keeps the pod, the second reports it as refused |

## Metrics

Ready-made alerts are in [alerts.yaml](../deploy/helm/reclaim/alerts.yaml) ([how to load them](installation.md#alerts)):

| Alert | Fires when |
|---|---|
| `ReclaimHasNoLeader` | no operator has been in charge for 3 minutes |
| `ReclaimPodOOMKilled` | a managed container was OOM killed in the last 10 minutes |
| `ReclaimGrowthBlocked` | a pod has waited 5 minutes for memory that its node does not have |
| `ReclaimAgentDown` | a sidecar has not answered for 10 minutes |
| `ReclaimPodEvicted` | the kubelet evicted a managed pod in the last 10 minutes |
| `ReclaimRestoreFails` | pods cannot get their original size back |
| `ReclaimObjectiveUnknown` | the query of a guard has not worked for 30 minutes |
| `ReclaimPossibleLeak` | memory held even in quiet moments has kept growing. [A sign, not proof](decisions/0013-growth-diagnosis.md) |
| `ReclaimShrinksFail` | more than half of a policy's shrinks fail, and at least 6 in an hour |
| `ReclaimReconcileErrors` | the operator has kept failing for 15 minutes |

The full list with descriptions is in [metrics.go](../operator/internal/controller/metrics.go).
