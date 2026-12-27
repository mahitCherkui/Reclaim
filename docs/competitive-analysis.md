# Competitive analysis

Reviewed 2026-12-22 from the primary sources linked below. Statements about how a
project behaves come from its own documentation or source. Statements marked
*to test* are hypotheses for `docs/benchmarking.md`, not findings.

**Not reviewed:** CAST AI, StormForge and Kubecost. They are commercial products
and I have not yet read their primary documentation, so this page makes no claim
about whether they purge an allocator before resizing. Do not claim Reclaim is the only
tool that does this.

## Summary

| Project | What it changes | Knows about allocator-held memory? | Relation to Reclaim |
|---|---|---|---|
| Kubernetes in-place resize | Mechanism only | No | Reclaim is built on it |
| Vertical Pod Autoscaler (VPA) | Requests and limits, from usage history | No | Direct competitor |
| Tuned jemalloc | Returns freed pages on a timer | It is the allocator | Direct competitor for the memory half |
| Autopilot (Google, not public) | Limits, from usage history | No | Closest in spirit; for Google's own cluster manager |
| Senpai / TMO (Meta) | Pushes cold pages out with `memory.reclaim` | No | Complementary: finds cold pages, needs swap for heap memory |
| TCMalloc release rate | Returns freed pages at a set rate | It is the allocator | Same role as tuned jemalloc |
| Goldilocks | Nothing; shows VPA recommendations | No | Complementary |
| Karpenter | Adds and removes nodes, based on pod requests | No | Complementary: lower requests give it more to remove |
| OpenCost | Nothing; reports cost | No | Complementary: measures the savings |

## Kubernetes in-place resize

The kubelet refuses to lower a memory limit when usage is at or above the new limit.
In v1.37.0, `validateMemoryResizeAction` compares each container's `UsageBytes` with its new
limit and, when the pod's own limit is falling, also compares pod usage. Failure leaves the pod in
`PodResizeInProgress` with reason `Error`. Two consequences shaped Reclaim:

- Usage includes page cache, which an allocator purge cannot free. Reclaim has to verify
  against raw `memory.current`, not only against its own estimate of what is needed.
- The request stays reserved while the resize is stuck.

Source: [kuberuntime_manager.go, v1.37.0](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/kubelet/kuberuntime/kuberuntime_manager.go).

## Vertical Pod Autoscaler

**What it does.** A recommender builds usage histograms, an updater applies changes, and an
admission webhook sets resources on new pods. `InPlaceOrRecreate` (GA in 1.6) tries an in-place
resize and falls back to recreating the pod. `InPlace` (alpha in 1.7) never evicts.

**Strengths.** Mature, handles CPU and memory, works for any language, no sidecar or library.

**Limits relevant here, from its documentation.**
- `InPlaceOrRecreate` recreates the pod if an update is in progress for more than an hour.
- `InPlace` treats a kubelet resize error as transient and retries. If an idle allocator is
  what holds the memory, retrying alone does not free it. *Still untested.*
- Long-running pods are updated only when a recommendation differs by more than 10% and the pod is over 12 hours old,
  or when requests are outside the recommended bounds.

**Where VPA wins.** Slow-moving workloads, non-C++ services, CPU, and teams that do not want
anything inside their pods.

Sources: [features.md](https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/features.md),
[known-limitations.md](https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/known-limitations.md) (master, after VPA 1.7).

## Autopilot

Google's Autopilot sets limits for jobs in its internal cluster manager from their usage history. It combines moving-window recommenders with an ensemble that picks the
cheapest by past cost. The paper reports slack of 23% for autopiloted jobs against 46% for others. It works across thousands of machines and has run in production, which Reclaim has not.
It does not talk to the allocator. Reclaim's learned strategy shares the idea of choosing by past cost, but decides *when* to shrink and in seconds instead of minutes.

Source: [Autopilot, EuroSys 2020](https://doi.org/10.1145/3342195.3387524).

## Senpai and Transparent Memory Offloading

Meta's Senpai writes to `memory.reclaim` until pressure (PSI) rises slightly, which moves pages nobody touches to swap or compressed memory. It finds *cold* data that is still
allocated, which Reclaim cannot. In return, heap memory needs swap, which many Kubernetes nodes do not have, and it does not change what the scheduler reserves. For memory the application
has already freed, asking the allocator is cheaper: nothing has to be written anywhere.

Sources: [TMO, ASPLOS 2022](https://doi.org/10.1145/3503222.3507731), [senpai](https://github.com/facebookincubator/senpai).

## Tuned jemalloc

`background_thread:true` with a short `dirty_decay_ms` returns memory without outside help, and
background threads avoid the case where an idle application never triggers purging. jemalloc's
tuning guide describes shorter decay as a trade of CPU for memory.

**Challenge to Reclaim.** Tuning costs one environment variable. It lowers *usage*, but nothing
lowers the *request*, so the scheduler still sees the full reservation. Tuned jemalloc with VPA is
therefore a stronger alternative than either alone, and Reclaim is benchmarked against it.

Source: [TUNING.md, 5.3.1](https://github.com/jemalloc/jemalloc/blob/5.3.1/TUNING.md).

## TCMalloc

`ProcessBackgroundActions` releases memory at a configured rate and `ReleaseMemoryToSystem`
releases on request. Its documentation warns that release does not lower peak usage and that jobs
should be provisioned for their peak. The same warning applies to Reclaim: it saves memory between
peaks and depends on growing in time for the next one. `ReleaseMemoryToSystem` would be the hook
for a future TCMalloc backend.

Source: [tuning.md](https://github.com/google/tcmalloc/blob/master/docs/tuning.md).

## Goldilocks, Karpenter, OpenCost

[Goldilocks](https://github.com/FairwindsOps/goldilocks) creates VPAs in recommendation mode and shows the results.
[Karpenter](https://github.com/kubernetes-sigs/karpenter) provisions nodes from pending pods' requests and removes nodes no longer needed.
[OpenCost](https://github.com/opencost/opencost) allocates cost to workloads. None resizes a running container.

## Where Reclaim can add something

1. Turning stuck shrinks into applied ones. Measured in `results/phase1.md`.
2. Lowering the request as well as usage, which allocator tuning alone cannot do.
3. Reacting in seconds using pressure and allocator state rather than usage history. Measured in [performance.md](performance.md).

## Does Reclaim need to exist?

For few people. Whoever can add `LD_PRELOAD` to a container can usually set `MALLOC_CONF` too, so the case "the allocator cannot be tuned" is rarer than it sounds.
What remains is resizing that takes seconds, looks before it resizes, and gives memory back when anything goes wrong.

A team running steady services, or services that already use a short decay, should first try
tuned jemalloc with VPA. Reclaim is aimed at bursty jemalloc services with long idle periods.
The benchmarks support that caution. With its time constants cut to about a minute, VPA on tuned jemalloc reserved about as little memory as Reclaim in both patterns of
the [comparison](performance.md#against-the-vertical-pod-autoscaler), and slightly less in an [earlier run](../results/history/bench-vpa-v1.json). Reclaim is worth its sidecar only where the allocator's settings cannot be changed, or where growing within
a second or two, checking before each resize and restoring on failure matter more than the last megabytes.
