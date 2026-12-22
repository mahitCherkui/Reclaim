# 0003: Build a fast, safe resize loop; do not claim to beat tuned jemalloc

**Context.** Experiment 3 (`results/exp3.md`): a prototype loop reserved 456 MiB against 768 MiB fixed,
with no OOM kills or restarts. The same loop driven by raw usage on default jemalloc reserved 761 MiB.
Driven by raw usage on *tuned* jemalloc it reserved 460 MiB, the same as the allocator-aware loop.

**Choice.** Build Reclaim as a fast resize controller. The agent makes it work whatever the allocator settings are.
Publicly state that tuned jemalloc plus an equally fast resizer saves the same memory.

**What the failed first run taught us** (`results/history/exp3-v1.md`):
- Cooldown must start after *growth*, not only after a shrink. Without it the controller cut the limit mid-burst.
- A limit that follows the request can kill the pod. A request-only policy reserved the same amount (444 MiB)
  without that risk, so the operator offers both: `limitPolicy: Fixed` (default) and `Follow`.

**Tradeoff.** With `Fixed`, a pod can use more than it requested, so a full node can come under memory
pressure. `Follow` keeps usage bounded but must win a race against each burst. Guaranteed pods need `Follow`,
because their request must equal their limit.
