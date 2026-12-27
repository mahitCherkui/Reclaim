# Design

Decisions with their full context are in [decisions/](decisions). This page explains the reasoning in one place.

## The problem

A bursty C++ service needs a lot of memory for a moment and little the rest of the time. The scheduler reserves its *request*
all day. Kubernetes can lower a running pod's memory without a restart, but the kubelet refuses to set a limit below
current usage. After a burst jemalloc still holds the freed pages, so usage stays high and the resize never
applies. In [experiment 1](../results/phase1.md) 20 of 20 such resizes got stuck, and 20 of 20 applied after a purge.

## Choosing the size

- `needed = usage - inactive page cache - dirty and muzzy allocator pages`, and never less than what the application has allocated. This is what would remain after a purge. With `Fixed`
  the inactive page cache is left out everywhere, because the kernel drops it by itself before anything gets killed. With `Follow` it counts, because the kubelet compares raw usage.
- `target = max(needed over the window) x (1 + headroom)`, plus, with `Follow`, expected growth during one reaction time, kept within
  `minMemory` and `maxMemory`. The target must also clear its own growth watermark by 5%, or a shrink would trigger a growth.
- The window maximum uses a monotonic queue: amortised O(1) per sample, and memory only for samples that could still be the maximum.
- A growth with `Fixed` goes to the size that covers the largest burst of the last 10 to 20 windows, or a fifth more than now if that is
  larger. With `Follow` it goes to 1.5 times the size or ten seconds of growth, because there a second step may come too late.
- A shrink must save at least `minShrinkPercent`, so small wobbles do not cause resizes.

The default does not forecast. A maximum over a window is easy to explain, and growth covers what it misses. `strategy: Learned` also uses
each pod's past quiet periods ([decision 0010](decisions/0010-learned-strategy.md)). It is optional, because its gain over a shorter window is small.

## Request or limit?

| | `Fixed` (default) | `Follow` |
|---|---|---|
| Request | moves | moves |
| Limit | stays as it is | equals the request |
| A burst faster than the operator | uses memory it did not reserve | **OOM kill** |
| Guaranteed pods | not possible | works |

The request is what the scheduler reserves, so moving only the request gives the savings without the OOM risk. The price is
that a full node can come under memory pressure if many pods burst together. `Follow` avoids that but must win a race
against each burst. It cannot win against memory allocated in a few milliseconds.

## Safety rules

1. `Observe` by default. Nothing changes until someone writes `mode: Enforce`.
2. Purge, then **measure**, then resize. A purge that freed too little stops the shrink.
3. A successful PATCH only means the API server agreed. A resize counts once pod status shows it applied.
4. Anything uncertain ends with *more* memory: a lost agent, an OOM kill, a stuck resize, a deleted policy.
5. Cooldown after growth as well as after a shrink. Our first prototype lacked this and killed pods in the middle of bursts.
6. A shrink that had to be taken back soon doubles the next cooldown, up to 16 times. A burst that grows the pod in several steps counts once. A pod cannot oscillate forever.
7. One shrink at a time per policy by default. Growths have no such limit.
8. Every resize names the size it expects to find, and the API server refuses it if that has changed. Neither another program's change nor a leader that has been replaced can be overwritten or cause harm ([decision 0014](decisions/0014-fenced-resizes.md)).
9. Pods with an active VPA, with an HPA on memory utilization, or already selected by an older policy, are refused with a reason.
10. A pod never gets more than its own original limit, whatever the policy says.
11. Nothing shrinks on a node under memory pressure, while an objective is missed, or without room under the [limit per node](decisions/0009-limit-per-node.md).

## What we decided against

- **Purging through `MALLOC_CONF` alone.** It works well, and [experiment 2](../results/phase1.md) shows `dirty_decay_ms:1000` holds less
  memory than purging on demand. It does not change what the scheduler reserves, which is what costs money. Use both if you like.
- **Injecting the sidecar with a webhook.** Convenient, but a failing webhook can stop pods from starting. `reclaimctl inject` makes the same changes to a manifest before it is applied, where a failure is visible and stops nothing ([decision 0008](decisions/0008-inject-without-a-webhook.md)).
- **A node agent instead of a sidecar.** Fewer pods, but it needs host privileges and access to every container's files.
- **Lowering `memory.high` first.** It throttles the service instead of failing cleanly, and Kubernetes does not own that setting per resize.
