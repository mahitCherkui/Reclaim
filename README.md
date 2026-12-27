# Reclaim

[![CI](https://github.com/mahitCherkui/Reclaim/actions/workflows/ci.yml/badge.svg)](https://github.com/mahitCherkui/Reclaim/actions/workflows/ci.yml)

**Shrinks the memory of running C++ services on Kubernetes, in place and without restarts.**

A bursty C++ service needs a lot of memory for a moment and little the rest of the time, but the scheduler reserves its peak all day.
Kubernetes can lower a running pod's memory. After a burst it often cannot: the allocator still holds the freed pages, usage looks
high, and the resize gets stuck. Reclaim makes the allocator return those pages, checks that they are gone, resizes the pod, and grows
it again when traffic comes back.

In [experiment 1](results/phase1.md), 0 of 20 attempts to lower a memory *limit* applied without a purge, and 20 of 20 applied after one. By default Reclaim lowers only the *request*,
which is what the scheduler counts. There the purge is what makes the smaller request true: without it the service would still hold the memory.

![Reserved and used memory of one service](docs/images/memory-timeline.svg)

**What to expect.** In our tests with default timings it reserved 39% less memory for a service that goes idle and 25% less with a burst every ten minutes, and nothing for one that is busy all the time. With shortened timings it was 41.6% on average over seven traffic patterns.
A tuned allocator with a much sped-up Vertical Pod Autoscaler came [about as low](#where-it-does-not-win).

> **Status: release candidate.** Tested on kind clusters on one laptop. Nobody runs it in production yet. It starts in a mode that changes nothing.

## Is it for you?

**Yes**, if you have services on jemalloc with bursts and long quiet periods, on Kubernetes 1.35 or later, and something to do with the freed room.

**No**, if memory use is flat, is mostly live data or page cache, the pods are small (the sidecar reserves 16 MiB in each), or the allocator is not jemalloc.

**Try this first:** `MALLOC_CONF=background_thread:true,dirty_decay_ms:1000`. It is one environment variable, and it lowers *used* memory more than Reclaim does.
It does not change what the scheduler *reserves*, which is what Reclaim is for. The two work well together.

## Quick start

You need Docker, [kind](https://kind.sigs.k8s.io), kubectl, Go and Python 3.

```bash
make demo
```

This creates a kind cluster, installs Reclaim, Prometheus and Grafana, and starts a bursting service. Then open <http://localhost:3000/d/reclaim>.

![Grafana dashboard](docs/images/dashboard.png)

`reclaimctl status` shows what each pod reserves and saves. In `Observe` mode, which changes nothing, it shows what you *could* save.

For a real cluster see [installation](docs/installation.md). Two steps attach a service. First add the library and the sidecar to its manifest:

```bash
reclaimctl inject -image REGISTRY/reclaim-agentd:TAG -f web.yaml | kubectl apply -f -
```

Then create a policy:

```yaml
apiVersion: reclaim.dev/v1alpha1
kind: ReclaimPolicy
metadata:
  name: search
spec:
  selector:
    matchLabels: { app: search }
  containerName: search
  mode: Observe      # change to Enforce when the reported targets look right
  minMemory: 256Mi
  maxMemory: 2Gi
```

## How it works

```mermaid
flowchart LR
  subgraph pod[Your pod]
    subgraph app[Your container]
      svc[C++ service + jemalloc] --- lib[libreclaim.so]
    end
    lib <-->|Unix socket| agentd[reclaim-agentd sidecar]
  end
  op[reclaim-operator] <-->|gRPC, mutual TLS| agentd
  op -->|pods/resize| api[Kubernetes API server]
  api --> kubelet -->|cgroup| app
  op -->|metrics| prom[Prometheus] --> graf[Grafana]
```

- **Shrink:** purge → measure → resize → wait until the kubelet has applied it → cool down. If any step fails, the old size comes back.
- **Grow:** the library checks usage 4 times a second (20 with `Follow`), and the agent tells the operator the moment it passes 80% of the request.
- **Safe by default:** only the request moves. The container's limit stays as it is, so a burst can use memory it did not reserve. That only works while the node has some: [if every pod bursts at once on a full node, some are killed](docs/performance.md#several-nodes). `maxNodeSavingsPercent` [makes that rare](docs/performance.md#limit-per-node), in return for fewer extra pods. It is 15 by default.
- **You set the price:** `cpuBudgetPercent` makes shrinks rarer when they cost too much CPU, in return for less memory saved ([how, and how well](docs/configuration.md#cpu-budget)). `paused` stops shrinking and still allows growth.
- **It can learn when to shrink:** `strategy: Learned` remembers how long each pod's quiet periods last. Off by default, because [its gain is modest](docs/performance.md#learned-strategy).
- **It can watch your objective:** a `guard` with a Prometheus query gives all memory back and stops shrinking while, for example, latency is too high.
- **It explains itself:** `reclaimctl explain` shows the last decision and its evidence, `reclaimctl simulate` replays a trace with other settings, and the status names the likely reason for growing memory, such as a possible leak.
- **When in doubt, more memory:** a lost agent, an OOM kill, a stuck resize or a deleted policy all give memory back.

Sequence diagrams and the state machine are in [architecture](docs/architecture.md); the reasons are in [design](docs/design.md).

## Results

All on one laptop, with time compressed and without the limit per node, which is on by default and lowers the saving on a full node. Compare the approaches with each other, not with other machines. Full tables with ranges: [performance](docs/performance.md).

<!-- results: written by `make report` -->

| Goal, set before measuring | Hoped for | Measured | Met |
|---|---|---|---|
| Less reserved memory than fixed sizing, sidecar included | 30 to 50% | 41.6% on average over 7 traffic patterns (24% to 69%) | yes |
| The same with the default timings (added after the goals were set) | 30 to 50% | 25% periodic, 39% idle, -2% surge | **no** |
| Resizes that Kubernetes applied | 99% or more | 100.0% (1196 of 1196). Counting shrinks the operator stopped itself: 99.92% of 1197 | yes |
| Shrink cycles in one run | 1,000 or more | 1,243 | yes |
| Restarts and OOM kills in that run | 0 | default `Fixed`: 0 and 0; `Follow`: 1 and 1 | **no** |
| The same for longer (added after the goals were set) | 10,000 or more, 0 restarts | default `Fixed`: 11,241, 0 failed resizes, 0 restarts, 0 OOM kills; `Follow`: 492, 12 restarts, 12 OOM kills | **no** |
| Extra CPU per request | under 2% | +4.5% (95% interval +2.6 to +8.2). Two identical services differed by -1.0% | **no** |
| The same in runs of 5 minutes (added after the goals were set) | under 2% | +9.8% (range of 5 runs +5.8 to +11.0) | **no** |
| The same with the default timings (added after the goals were set) | under 2% | +0.9% (range of 5 runs +0.3 to +2.1) | **not shown** |
| Extra p99 latency | under 5% | +0.0% (95% interval -1.2 to +1.3). Two identical services differed by +0.9% | yes |
| The same with the default timings (added after the goals were set) | under 5% | +0.5% (range of 5 runs -3.0 to +1.2), but only 10 purges fell into it | **not shown** |
| p99 of only those requests that overlap a purge (added after the goals were set) | under 5% | 3.51 to 3.33 ms after 300 MiB; 3.63 to 3.31 ms after 1000 MiB | yes |
| Requests in the latency test | 1,000,000 or more | 4,500,000, of which 900,000 with Reclaim enforcing; 0 failed | yes |
| Pods managed at once | 100 or more | 130 on one node | yes |
| Fault scenarios handled as expected | 10 or more | 30 of 30 | yes |

Averages over all traffic patterns, MiB:

| | `fixed` | `fixed-tuned` | `observe` | `enforce` | `enforce-follow` | `enforce-tuned` |
|---|---|---|---|---|---|---|
| Reserved, with sidecar | 768 | 768 | 784 | 448 | 592 | 455 |
| Used | 449 | 194 | 455 | 269 | 233 | 194 |
| OOM kills | 3 | 0 | 2 | 3 | 26 | 0 |
<!-- end of results -->

`fixed` is request = limit = 768 MiB. `tuned` adds the jemalloc setting above. `follow` also lowers the limit. More in [how the benchmarks work](docs/benchmarking.md).

![Reserved memory by traffic pattern](docs/images/memory-reserved.svg)

### Where it does not win

See the [notes on the results](docs/performance.md#reading-the-results). In short:

- Tuned jemalloc uses less memory on the node.
- **Tuned jemalloc with a VPA whose time constants are cut to about a minute reserves about as little as Reclaim in both patterns we compared**, without a sidecar.
  VPA is not meant to run that way, and as shipped it did not react within the ten-minute test. But if you can change `MALLOC_CONF`, try that pair first.
- `limitPolicy: Follow` gets pods killed when a burst is faster than the operator.
- Reclaim costs more CPU than we aimed for.

What is left for Reclaim: services whose allocator settings you cannot or do not want to change, growth within a second or two of a burst, and undoing
anything that goes wrong.

## Compared with

| | Lowers used memory | Lowers reserved memory | Reacts in | Changes your pod |
|---|---|---|---|---|
| **Reclaim** | On demand | Yes | Seconds | Sidecar and `LD_PRELOAD` |
| Tuned jemalloc | Continuously | No | Seconds | One variable |
| [VPA](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler) | No | Yes | Hours to days, by design; about a minute if reconfigured | Nothing |

VPA also handles CPU and every language. Details: [competitive analysis](docs/competitive-analysis.md).

## Limitations

- jemalloc 5.3 with glibc, cgroup v2, one container per pod, memory only.
- Reserved memory is not saved money until other pods use the room.
- Whoever may create a policy can resize the pods in that namespace, within their original limits.
- If many pods on a full node burst together, growth may have to wait. [What to do](docs/production-readiness.md#runbook).
- Not tested: cloud providers, nodes on separate machines, real traffic, runs longer than hours, amd64 performance.

## Documentation

[Installation](docs/installation.md) · [Configuration](docs/configuration.md) · [Troubleshooting](docs/troubleshooting.md) · [Security](docs/security.md) ·
[Production readiness and runbook](docs/production-readiness.md) · [Benchmarking](docs/benchmarking.md) · [Simulation](docs/simulation.md) · [Reviews](docs/reviews.md) · [Ideas](docs/ideas.md) · [Decisions](docs/decisions) · [Changelog](CHANGELOG.md)

## Roadmap

1. Published, signed and scanned images.
2. A test on a multi-node cluster in a cloud, with real traffic.
3. A TCMalloc backend (`ReleaseMemoryToSystem`).
4. Several operators, split by namespace.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). `make help` lists every command.
