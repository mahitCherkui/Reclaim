# Design

Decisions with their full context are in [decisions/](decisions). This page explains the reasoning in one place.

## The problem

A bursty C++ service needs a lot of memory for a moment and little the rest of the time. The scheduler reserves its *request*
all day. Kubernetes can lower a running pod's memory without a restart, but the kubelet refuses to set a limit below
current usage. After a burst jemalloc still holds the freed pages, so usage stays high and the resize never
applies. In [experiment 1](../results/phase1.md) 20 of 20 such resizes got stuck, and 20 of 20 applied after a purge.

## Choosing the size

- `needed = usage - inactive page cache - dirty and muzzy allocator pages`. This is what would remain after a purge.
- `target = max(needed over the window) x (1 + headroom)`, plus expected growth during one reaction time, kept within
  `minMemory` and `maxMemory`. The target must also clear its own growth watermark by 5%, or a shrink would trigger a growth.
- The window maximum uses a monotonic queue: amortised O(1) per sample, and memory only for samples that could still be the maximum.
- A shrink must save at least `minShrinkPercent`, so small wobbles do not cause resizes.

There is no forecasting. A maximum over a window is easy to explain, and growth covers what it misses.

## Request or limit?

| | `Fixed` (default) | `Follow` |
|---|---|---|
| Request | moves | moves |
| Limit | stays at `maxMemory` | equals the request |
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
6. A shrink that had to be taken back soon doubles the next cooldown, up to 16 times. A pod cannot oscillate forever.
7. One shrink at a time per policy by default. Growths have no such limit.
8. A shrink is conditional on the pod's `resourceVersion`, so it cannot overwrite somebody else's change. Growth is not conditional.
9. Pods with an active VPA, or already selected by an older policy, are refused with a reason.

## What we decided against

- **Purging through `MALLOC_CONF` alone.** It works well, and [experiment 2](../results/phase1.md) shows `dirty_decay_ms:1000` holds less
  memory than purging on demand. It does not change what the scheduler reserves, which is what costs money. Use both if you like.
- **Injecting the sidecar with a webhook.** Convenient, but a failing webhook can stop pods from starting. The pod changes are about 20 lines.
- **A node agent instead of a sidecar.** Fewer pods, but it needs host privileges and access to every container's files.
- **Lowering `memory.high` first.** It throttles the service instead of failing cleanly, and Kubernetes does not own that setting per resize.
