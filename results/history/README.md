# Superseded results

Kept so that failed designs and earlier versions stay visible.

| File | Why it was superseded |
|---|---|
| `exp3-v1.*` | The prototype had no cooldown after growth and killed pods in the middle of bursts |
| `bench-memory-v1.json` | Stopped after 5 of 12 batches: the timelines showed two sizing bugs. Need could be computed below what the application had allocated, and two readings milliseconds apart looked like steep growth, which kept requests high for a full window after each purge |
| `bench-reliability-v1.json` | Reports 0 OOM kills for `follow`, but its one restart was an OOM kill that Kubernetes did not label. The operator and the benchmark now both recognize it |
| `bench-redis-v1.json` | Measured speed with all twelve servers and their clients running at once, on 10 CPUs. A phase with one server at a time was added |
