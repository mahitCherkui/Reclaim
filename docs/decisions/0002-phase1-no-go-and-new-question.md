# 0002: The original hypothesis failed; test reservation instead

**Context.** Phase 1 had two criteria, fixed before the runs. The first passed: a Kubernetes shrink
was stuck in 20/20 runs without a purge and applied in 20/20 with one. The second failed:
purge-on-demand did not clearly beat every tuned jemalloc setting on either traffic pattern.
`background_thread:true,dirty_decay_ms:1000` held less memory (44 vs 85 MiB on sparse, 111 vs
166 MiB on train) with CPU and p99 that were not clearly different. See `results/phase1.md`.

**What is disproven.** "Purging only before a shrink is cheaper than tuning the allocator."
Reclaim must not claim this.

**What is still open.** Experiment 2 measured memory *used*. Kubernetes schedules on memory
*requested*, and allocator tuning never changes a request. The new question is whether a fast
resize loop lowers reserved memory safely, and whether allocator awareness adds anything to it
once jemalloc is tuned.

**Choice.** Run experiment 3 with a throwaway prototype before writing the agent or operator. It
includes tuned jemalloc plus a plain usage-based resizer, the simplest design that could make
the allocator-aware part unnecessary.

**Tradeoff.** Delays the build, but avoids building on a claim the data does not support.
