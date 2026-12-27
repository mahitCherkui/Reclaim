# Superseded results

Kept so that failed designs and earlier versions stay visible.

| File | Why it was superseded |
|---|---|
| `exp3-v1.*` | The prototype had no cooldown after growth and killed pods in the middle of bursts |
| `bench-memory-v1.json` | Stopped after 5 of 12 batches: the timelines showed two sizing bugs. Need could be computed below what the application had allocated, and two readings milliseconds apart looked like steep growth, which kept requests high for a full window after each purge |
| `bench-reliability-v1.json` | Reports 0 OOM kills for `follow`, but its one restart was an OOM kill that Kubernetes did not label. The operator and the benchmark now both recognize it |
| `bench-redis-v1.json` | Measured speed with all twelve servers and their clients running at once, on 10 CPUs. A phase with one server at a time was added |
| `bench-memory-v2.json` | Every growth went straight to `maxMemory`, and the sidecar requested 32 MiB. Both were changed ([decision 0006](../../docs/decisions/0006-cheaper-watching-and-tighter-growth.md)) |
| `bench-latency-v1.json` | The agent asked the library for usage 20 times a second ([decision 0006](../../docs/decisions/0006-cheaper-watching-and-tighter-growth.md)). `fixed` always started first, and nothing showed how much two identical services differ |
| `bench-latency-v2.json` | Reported +11.7% CPU for `enforce`, but also +13.2% for `fixed-tuned`, which has no Reclaim in it. Still no control and no change of order. The next version has both and measures the CPU of Reclaim's own threads directly |
| `bench-memory-v3.json` | Before ten reviews led to changes in the operator, the library and the sidecar (docs/reviews.md): page cache no longer counts, a purge has its own thread, limits are left alone. Everything was measured again |
| `bench-latency-v3.json` | As `bench-memory-v3.json` |
| `bench-reliability-v2.json` | As `bench-memory-v3.json` |
| `bench-faults-v1.json` | As `bench-memory-v3.json` |
| `bench-scale-v1.json` | As `bench-memory-v3.json` |
| `bench-redis-v2.json` | As `bench-memory-v3.json` |
| `bench-nodelimit-v1.json` | As `bench-memory-v3.json` |
| `bench-purge-latency-v1.json` | 28 pods of a stopped benchmark were still running on the same computer, and purges took about twice as long as without them. The next version records what else is running and uses four times as many cycles |
| `bench-faults-v2.json` | 29 of 30. The script needed several tries to stop the operator in mid-cycle, which looked like oscillation, and then waited 60 s for a shrink that was due after 80. It now freezes the operator faster and waits longer |
| `bench-diagnose-v1.json` | 18 of 21: fragments were taken for growing data in all three cases. The operator kept the lowest amount of holes in each period, and a busy moment fills the holes for an instant. It now counts the holes at the quietest moment |
