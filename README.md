# Reclaim

[![CI](https://github.com/mahitCherkui/Reclaim/actions/workflows/ci.yml/badge.svg)](https://github.com/mahitCherkui/Reclaim/actions/workflows/ci.yml)

**Shrinks the memory of running C++ services on Kubernetes, in place and without restarts.**

A bursty C++ service needs a lot of memory for a moment and little the rest of the time, but the scheduler reserves its peak all day.
Kubernetes can lower a running pod's memory. After a burst it often cannot: the allocator still holds the freed pages, usage looks
high, and the resize gets stuck. Reclaim makes the allocator return those pages, checks that they are gone, resizes the pod, and grows
it again when traffic comes back.

In [experiment 1](results/phase1.md), 0 of 20 resizes applied without a purge and 20 of 20 applied after one.

![Reserved and used memory of one service](docs/images/memory-timeline.svg)

> **Status: release candidate.** Tested on one kind cluster on one laptop. Nobody runs it in production yet. It starts in a mode that changes nothing.

## Is it for you?

**Yes**, if you have services on jemalloc with bursts and long quiet periods, on Kubernetes 1.35 or later, and something to do with the freed room.

**No**, if memory use is flat, is mostly live data or page cache, or the allocator is not jemalloc.

**Try this first:** `MALLOC_CONF=background_thread:true,dirty_decay_ms:1000`. It is one environment variable, and it lowers *used* memory more than Reclaim does.
It does not change what the scheduler *reserves*, which is what Reclaim is for. The two work well together.

## Quick start

You need Docker, [kind](https://kind.sigs.k8s.io), kubectl, Go and Python 3.

```bash
make demo
```

This creates a kind cluster, installs Reclaim, Prometheus and Grafana, and starts a bursting service. Then open <http://localhost:3000/d/reclaim>.

![Grafana dashboard](docs/images/dashboard.png)

For a real cluster see [installation](docs/installation.md). A policy looks like this:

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
- **Grow:** the agent checks usage 20 times a second and tells the operator the moment it passes 80% of the request.
- **Safe by default:** only the request moves. The limit stays at `maxMemory`, so a burst uses memory it did not reserve instead of being killed.
- **When in doubt, more memory:** a lost agent, an OOM kill, a stuck resize or a deleted policy all give memory back.

Sequence diagrams and the state machine are in [architecture](docs/architecture.md); the reasons are in [design](docs/design.md).

## Results

All on one laptop, with time compressed. Compare the approaches with each other, not with other machines. Full tables with ranges: [performance](docs/performance.md).

<!-- results: written by `make report` -->

| Goal, set before measuring | Hoped for | Measured | Met |
|---|---|---|---|
| Less reserved memory than fixed sizing, sidecar included | 30 to 50% | 29.8% on average over 7 traffic patterns (6% to 62%) | **no** |
| Resizes that Kubernetes applied | 99% or more | 100.0% (1200 of 1200). Counting shrinks the operator stopped itself: 100.0% of 1200 | yes |
| Shrink cycles in one run | 1,000 or more | 1,299 | yes |
| Restarts and OOM kills in that run | 0 | default `Fixed`: 0 and 0; `Follow`: 0 and 0 | yes |
| Extra CPU per request | under 2% | +6.0% | **no** |
| Extra p99 latency | under 5% | -0.8% | yes |
| Requests in the latency test | 1,000,000 or more | 1,440,000, of which 360,000 with Reclaim enforcing; 0 failed | yes |
| Pods managed at once | 100 or more | 130 on one node | yes |
| Fault scenarios handled as expected | 10 or more | 15 of 15 | yes |

Averages over all traffic patterns, MiB:

| | `fixed` | `fixed-tuned` | `observe` | `enforce` | `enforce-follow` | `enforce-tuned` |
|---|---|---|---|---|---|---|
| Reserved, with sidecar | 768 | 768 | 800 | 539 | 588 | 541 |
| Used | 445 | 193 | 451 | 279 | 237 | 194 |
| OOM kills | 3 | 0 | 3 | 3 | 25 | 0 |
<!-- end of results -->

`fixed` is request = limit = 768 MiB. `tuned` adds the jemalloc setting above. `follow` also lowers the limit. More in [how the benchmarks work](docs/benchmarking.md).

![Reserved memory by traffic pattern](docs/images/memory-reserved.svg)

### Where it does not win

See the [notes on the results](docs/performance.md#reading-the-results). In short:

- Tuned jemalloc uses less memory on the node.
- **Tuned jemalloc with a VPA whose time constants are cut to about a minute reserved less than Reclaim in both patterns we compared**, without a sidecar.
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
- If many pods on a full node burst together, growth may have to wait. [What to do](docs/production-readiness.md#runbook).
- Not tested: cloud providers, several nodes, real traffic, runs longer than hours, amd64 performance.

## Documentation

[Installation](docs/installation.md) · [Configuration](docs/configuration.md) · [Troubleshooting](docs/troubleshooting.md) · [Security](docs/security.md) ·
[Production readiness and runbook](docs/production-readiness.md) · [Benchmarking](docs/benchmarking.md) · [Decisions](docs/decisions) · [Changelog](CHANGELOG.md)

## Roadmap

1. Published, signed and scanned images.
2. A test on a multi-node cluster in a cloud, with real traffic.
3. A TCMalloc backend (`ReleaseMemoryToSystem`).
4. Several operators, split by namespace.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). `make help` lists every command.
