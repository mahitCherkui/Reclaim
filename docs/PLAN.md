# Reclaim: build plan

Memory autoscaler for C++ services on Kubernetes. A C++ agent measures memory a service holds but no longer uses, and frees it on request. A Go operator then lowers the pod's memory request and limit in place, with no restart, and raises them again when the service needs more.

## How to use this plan (instructions for Claude Code)

- Work on one phase at a time. At the end of each phase, run its "Done when" checks, show me the real output, and stop until I say continue.
- **Phase 1 is a go/no-go experiment. Do not write the agent, sidecar or operator before it passes.**
- Never invent or estimate a result. Every number in the README or `results/` must come from a script in this repo that I can rerun. If a result is bad, report it.
- Before relying on Kubernetes, jemalloc, controller-runtime or gRPC behavior you are unsure of, check the docs or source for the pinned version.
- Keep dependencies small. Do not add Kafka, a database, a cloud provider, a service mesh or ML.
- Write tests with each component, not at the end. Make small commits with clear messages.
- Before each core piece (`mallctl` code, shrink state machine, limit calculation), explain the design in a few sentences and let me question it. I have to defend this code in interviews.
- Record important decisions in `docs/decisions/` as short notes: context, choice, tradeoff.

## The problem

Allocators such as jemalloc keep freed pages so later allocations are fast. The kernel still counts those pages against the container, so an idle service can look full.

Kubernetes 1.35+ can lower a running container's memory limit without a restart. But if usage is above the new limit, the kubelet **skips the change** and the pod stays at `PodResizeInProgress`. The memory stays reserved.

**Hypothesis:** freeing allocator-held memory first turns shrinks that would get stuck into shrinks that succeed, without the constant CPU cost of tuning the allocator to release memory aggressively all the time.

Two traps:

1. **"Shrinking first crashes the pod" is not the claim.** That can happen when a cgroup limit is cut directly. Through Kubernetes, the usual result is a stuck resize. The kubelet check is best effort, so a spike just after it can still cause an OOM kill.
2. **Tuned jemalloc is the baseline to beat.** `background_thread:true` with a short `dirty_decay_ms` returns memory by itself. Comparing only with default settings would be misleading.

## Scope

**Version 1:** Linux, cgroup v2, Kubernetes 1.35+, jemalloc 5.3+, one target container per pod, memory only.

**Not in version 1:** tcmalloc or glibc, CPU resizing, automatic injection with a webhook, multi-cluster, Windows, swap.

## Architecture

```
 Pod
 +--------------------------------------------------+
 |  target container             sidecar            |
 |  +----------------------+     +---------------+  |
 |  | C++ service          |     | reclaim-agentd|  |
 |  | + jemalloc           |     | (C++, gRPC)   |  |
 |  | + libreclaim.so  <---UDS--->               |  |
 |  +----------------------+     +-------^-------+  |
 +---------------------------------------|----------+
                                         | gRPC
                              +----------v----------+
                              | reclaim-operator    |
                              | (Go)                |
                              +----------+----------+
                                         | pods/resize
                                 Kubernetes API
```

| Component | Language | Job |
|---|---|---|
| `libreclaim.so` | C++20 | Loaded into the service. Reads jemalloc stats and the container's own cgroup files. Purges on command. |
| `reclaim-agentd` | C++20 | Sidecar. Talks to the library over a Unix socket and serves gRPC. |
| `reclaim-operator` | Go | Watches `ReclaimPolicy` objects, picks targets, runs the shrink/grow state machine. |
| `burstd` | C++20 | Test server that allocates in bursts, then goes quiet. |
| `loadgen` | Go | Sends repeatable traffic and records latency. |

**Why split the library and sidecar?** Putting gRPC inside someone else's process risks symbol clashes and adds memory. The library should depend only on libc, pthreads and the C++ runtime. **The sidecar's own memory must be subtracted from any savings we report.**

## Repo layout

```
reclaim/
  CLAUDE.md
  README.md
  Makefile
  proto/reclaim/v1/agent.proto
  cpp/
    CMakeLists.txt
    libreclaim/
    agentd/
    burstd/
    tests/
    bench/
  operator/            # Kubebuilder project
    api/v1alpha1/
    internal/controller/
    internal/policy/   # pure functions: target calculation
  loadgen/
  deploy/              # kind config, manifests, Prometheus, Grafana
  experiments/         # one script per experiment
  results/             # raw output + environment info
  docs/decisions/
  .github/workflows/
```

## Phase 0: setup

1. Check the machine: OS, architecture, Docker, Go, CMake, kubectl, kind. Tell me what is missing before installing anything.
2. On macOS, build and run all Linux code in containers. Confirm the Docker VM uses cgroup v2 and whether `memory.pressure` exists.
3. Create the layout, a `Makefile`, and a dev container image with the C++ and Go toolchains.
4. Write `CLAUDE.md`: the working rules above, build and test commands, and pinned versions.
5. Start a kind cluster with a node image on Kubernetes 1.35 or newer. Pin the image by digest.
6. Resize a sample pod's memory up and down with `kubectl patch --subresource resize`.

**Done when:** `make cluster-up` works from a clean state, and the sample pod resizes both ways with restart count 0.

## Phase 1: prove the idea (go/no-go)

Build only `burstd` and scripts.

**`burstd`:** an HTTP server linked with jemalloc.

- `POST /burst?mb=N&hold_ms=T` allocates N MB in mixed sizes across several threads, touches every page, holds it, then frees it
- `POST /purge` purges all jemalloc arenas
- `GET /stats` returns jemalloc `allocated`, `active`, `resident`, dirty and muzzy bytes, plus cgroup `memory.current` and `anon`
- `GET /work` does a small fixed task, for measuring latency

**Experiment 1: order of operations.** Burst, free, then lower the limit to a value above live memory but below held memory.

| Case | How the limit is lowered | Purge first? |
|---|---|---|
| A | directly on the cgroup (`docker update`) | no |
| B | directly on the cgroup | yes |
| C | Kubernetes resize | no |
| D | Kubernetes resize | yes |

Run each case at least 20 times. Record: applied, stuck or killed; time to apply; memory before and after; restart count.

**Experiment 2: tuned allocator.** Run the same bursty traffic with:

- default jemalloc
- tuned jemalloc (`background_thread:true`, `dirty_decay_ms` at 0, 1000 and 5000)
- default jemalloc plus a purge only before each shrink

Record memory held over time, CPU time, page faults, and p50/p99 latency.

**Go if both are true:**

- D succeeds in at least 95% of runs, while C is stuck or fails in most
- Purging only before a shrink either saves clearly more memory than tuned jemalloc, or uses clearly less CPU or p99 latency for similar savings

**If C already succeeds,** find out why (for example, jemalloc had already released the pages) before changing anything.
**If tuned jemalloc wins on everything,** stop and tell me. The project needs a new angle, and that finding is worth writing up.

**Done when:** `make exp1 exp2` regenerates the raw data and a one-page `results/phase1.md` with a clear go or no-go.

## Phase 2: C++ library and sidecar

**`libreclaim.so`**

- Find `mallctl` at runtime. If it is missing, log once and disable itself. Never crash the host process.
- Refresh jemalloc's `epoch` before reading stats.
- Count reclaimable memory as dirty + muzzy pages. Report `active - allocated` separately as fragmentation, because a purge cannot free it.
- Purge with `arena.<all>.purge`. Pass no value; this call rejects one.
- Read `memory.current`, `memory.max`, `memory.stat`, `memory.events` and `memory.pressure` from inside the container. Handle missing files.
- Use one background thread. Do nothing on the allocation path.
- Serve a small, versioned, length-prefixed protocol on a Unix socket in a shared `emptyDir`. Restrict socket permissions and reject malformed messages.
- Handle `fork()` and clean shutdown.

**`reclaim-agentd` gRPC API**

```proto
service ReclaimAgent {
  rpc GetStats(GetStatsRequest) returns (MemoryStats);
  rpc Purge(PurgeRequest) returns (PurgeResult);       // before/after bytes, duration
  rpc WatchPressure(WatchRequest) returns (stream PressureEvent);
}
```

`Purge` takes a request ID so retries are safe, and is rate limited.

**Tests:** GoogleTest unit tests; a fake cgroup directory; an integration test against `burstd`; AddressSanitizer, UBSan and ThreadSanitizer builds (sanitizers replace the allocator, so test jemalloc-specific code in a separate normal build); a fuzz test for the socket parser.

**Benchmarks:** the cost of `GetStats`, how long a purge takes by heap size, and the effect on `/work` p99 during a purge.

**Done when:** tests pass, sanitizers are clean, and `results/agent-overhead.md` reports measured overhead.

## Phase 3: Go operator

**Custom resource**

```yaml
apiVersion: reclaim.dev/v1alpha1
kind: ReclaimPolicy
metadata:
  name: burstd
spec:
  selector:
    matchLabels: { app: burstd }
  containerName: burstd
  mode: Observe          # Observe | Enforce
  minMemory: 128Mi
  maxMemory: 1Gi
  headroomPercent: 20
  window: 5m
  cooldown: 2m
```

`Observe` only reports what it would do. It is the default.

**Choosing the target** (pure functions in `internal/policy`)

```
needed  = memory.current - inactive_file - reclaimable
target  = max(needed over window) + headroom
headroom = max(headroomPercent, fastest recent growth x measured reaction time)
limit   = clamp(target, minMemory, maxMemory)
```

**Shrink state machine**

```
Stable -> Purging -> Verifying -> Resizing -> Cooldown -> Stable
             |           |            |
             +-----------+------------+--> Backoff (restore the old size if needed)
```

- **Purging:** ask the agent to free memory.
- **Verifying:** read usage again. Continue only if it is below the new limit by a safety margin.
- **Resizing:** patch `pods/resize`, then wait for `status.containerStatuses[].resources` to match. A successful patch alone does not mean the resize was applied.
- **Growing** skips the queue: on a pressure event, raise the limit right away from any state.

**Rules**

- Change the memory **request** along with the limit. The request is what the scheduler reserves, so lowering only the limit saves nothing for the cluster.
- Preserve the pod's QoS class. For Guaranteed pods, request must equal limit.
- Require `resizePolicy: NotRequired` for memory, and refuse pods set to `RestartContainer`.
- Handle `PodResizePending` (`Deferred`, `Infeasible`) and `PodResizeInProgress` (including `Error`).
- After a timeout, set the old values back so the pod is not left half-resized.
- Growing can fail when the node is full. Surface it in status, an event and a metric.
- If the agent is unreachable, make no changes.
- Skip pods managed by a VerticalPodAutoscaler.
- Limit how many pods shrink at once, so replicas do not all purge together.
- Keep state in the resource status so an operator restart is safe.
- Use least-privilege RBAC.

**Tests:** table tests for target calculation; state machine tests with a fake clock and fake agent; envtest for the controller; kind end-to-end tests. envtest has no kubelet, so real resizes can only be tested in kind.

**Done when:** in kind, `burstd` shrinks after a burst and grows on the next one with restart count 0, and killing the operator mid-resize leaves the pod healthy.

## Phase 4: observability

- Prometheus metrics: reclaimable bytes, bytes freed, request and limit over time, resize results by reason, purge duration, time to grow, OOM kills.
- One Grafana dashboard, checked in as JSON: memory used vs. reserved, resizes, p99 latency, OOM kills.
- Kubernetes events for each shrink, growth and refusal.

**Done when:** `make demo` starts everything and the dashboard shows a full burst cycle.

## Phase 5: evaluation

**Compare:**

1. Fixed limits, default jemalloc
2. Fixed limits, tuned jemalloc
3. VerticalPodAutoscaler in `InPlaceOrRecreate` mode
4. Reclaim

**Workloads:** `burstd` with periodic, random and slowly growing traffic, plus Redis. Redis normally bundles its own jemalloc, which hides `mallctl` from the library. Build it with `MALLOC=libc` and preload jemalloc and `libreclaim.so`. State this in the results.

**Metrics:** average reserved memory (GiB-hours, sidecar included), successful shrink rate, OOM kills, restarts, p50/p99 latency, CPU time, time to grow.

**Fault tests:** kill the operator mid-resize, kill the sidecar, burst right after a shrink, fill the node so growth is refused, drop the network between operator and agent.

**Method:** same traffic seed for every setup, at least 5 runs each, report the median and spread, and save hardware and version details with the raw data. Give VPA enough history to be fair. List every case where Reclaim loses.

**Done when:** `make eval` regenerates every table and chart in the README.

## Phase 6: polish

- README: the problem in three sentences, main result, architecture diagram, one-command demo, results, limitations, how it compares with VPA and tuned jemalloc.
- CI on every push: C++ and Go builds, tests, linters (clang-tidy, golangci-lint), sanitizers, kind end-to-end test.
- A 60-second demo recording: a shrink that gets stuck without Reclaim next to one that succeeds with it.
- `docs/design.md`: main decisions, rejected options, known failure cases.
- Tagged v0.1.0 release with container images.

## Stretch goals (only after Phase 6)

Pick at most one: a webhook that adds the library and sidecar automatically, tcmalloc support, or choosing which pods to shrink across a whole node.

## Resume bullets (fill in only with measured results)

**Reclaim: Memory Autoscaler for C++ Services on Kubernetes** | C++20, Go, Kubernetes, gRPC, jemalloc, Prometheus, Docker

- Engineered a Go Kubernetes operator that resizes running C++ services without restarts, cutting reserved memory [N]% versus tuned jemalloc across [N] bursty workloads
- Built a C++20 agent that uses jemalloc and cgroup v2 statistics to find and free reclaimable memory, adding [N]% to p99 latency
- Designed a purge-verify-resize protocol over gRPC that raised successful in-place memory shrinks from [N]% to [N]%, validated with fault-injection tests

## Questions to be ready for

- Why not just turn on jemalloc's background thread and short decay?
- What happens if traffic spikes right after a shrink?
- Why change the request as well as the limit?
- How is this different from VerticalPodAutoscaler?
- What can a purge not free?
- What happens if the operator dies halfway through a resize?

## References

- Kubernetes: resize container resources: https://kubernetes.io/docs/tasks/configure-pod-container/resize-container-resources/
- Kubernetes 1.35 in-place resize announcement: https://kubernetes.io/blog/2025/12/19/kubernetes-v1-35-in-place-pod-resize-ga/
- jemalloc: https://github.com/jemalloc/jemalloc
