# Resume bullets

Every number is measured and listed with its source [below](#where-the-numbers-come-from). Four rules before you use one:

1. Only claim what you can explain. [interview-preparation.md](interview-preparation.md) has the questions. Say openly that you built this with an AI assistant if asked.
2. Keep the setting: a benchmark on one laptop. Never write "in production" or a dollar amount.
3. If you compare it with VPA or tuned jemalloc, also say where they win: see [the notes](performance.md#reading-the-results).
4. If you rerun the benchmarks, update the numbers.

## Software engineering

- Built a Kubernetes memory autoscaler in C++20 and Go that shrinks running services without restarts;
  1,200 of 1,200 resizes applied with 0 restarts and 0 failed requests in a 15-minute endurance run. [E]
- Designed the resize logic as a pure state machine and tested it with random event sequences, a fake clock and a
  fake kubelet; an end-to-end test kills the operator in mid-cycle on a real cluster. [T]
- Wrote benchmarks that disproved my first hypothesis, kept the result in the repository and changed the design;
  the final version reserves 29.8% less memory than fixed sizing across 7 traffic patterns. [M]

## Backend

- Built a gRPC sidecar in C++ with mutual TLS, idempotent purges and a server-streamed pressure signal;
  one full memory reading takes 148 µs at the median and 201 µs at p99. [O]
- Kept p99 latency unchanged (-0.8%) while resizing a service at 1,000 requests a second;
  1.44 million requests across four configurations with none failed. [L]
- Made purges safe to retry with request IDs and a minimum interval, so that a timed-out call never
  repeats its work; 1,200 purge-and-resize cycles completed without a failed purge. [E]

## Infrastructure

- Cut the memory a bursty service reserves by 35.5%, and by 62.4% once it goes idle, by returning
  allocator pages before each in-place pod resize. [M]
- Packaged the system as a Helm chart with least-privilege RBAC, non-root containers and generated TLS
  certificates; one command creates a cluster with operator, Prometheus, Grafana and a demo. [T]
- Found why Kubernetes memory shrinks get stuck: 0 of 20 resizes applied after a burst, and 20 of 20
  once the allocator had been purged, at a median of 124 ms. [P]

## Distributed systems

- Made a Kubernetes operator crash-safe by saving original sizes before the first change; a replacement
  operator resumed an interrupted resize in 11 seconds with no failed request. [F]
- Combined a level-triggered reconcile loop with a push stream, so that pods grow within seconds of a burst;
  growth requests took 15 ms at the median and 71 ms at p99 across 24 pods. [E]
- Verified 15 of 15 fault scenarios, including a frozen API server, a network cut and an operator crash;
  a probe every 100 ms saw no failed request. [F]

## Cloud

- Built a custom-resource API for memory policies on Kubernetes 1.37 with validation, safe defaults and
  conflict detection against the Vertical Pod Autoscaler. [T]
- Managed 130 pods with one operator using 0.21 CPU cores and 107 MiB, at 626 resizes a minute;
  no resize failed and no pod restarted. [S]
- Compared two resize policies under the same bursts and chose the safer default: 25 OOM kills when limits
  also shrink, against 3 when only requests do, the same 3 as without any resizing. [M]

## Site reliability

- Designed an autoscaler that fails towards more memory: lost agents, stuck resizes and OOM kills all
  restore the original size, checked by 15 injected faults with 0 service restarts. [F]
- Traced a container restart to an OOM kill that Kubernetes had not reported, using kernel and containerd
  logs; fixed the operator and the benchmark that had counted it as zero. [D]
- Wrote the dashboard, alerting guide, runbook and rollback procedure; deleting a policy restored
  the pod in 0.9 seconds, even after the operator had been down. [F]

## C++ systems

- Wrote a preloadable C++20 library that controls jemalloc inside unmodified programs, with its own thread,
  no heap allocation in its loop, and safe handling of signals and fork. [T]
- Returned 1 GiB of freed memory to the kernel in about 25 ms from inside a running process,
  without stopping it or changing its code. [O]
- Tested with AddressSanitizer, UndefinedBehaviorSanitizer, ThreadSanitizer and a protocol fuzzer in CI;
  the library is 196 KB and has no dependencies. [O] [T]

## Performance

- Found two sizing bugs by reading timelines instead of averages: jemalloc's counters included pages the
  kernel never backed, and readings milliseconds apart looked like steep growth. [D]
- Measured six configurations side by side over 126 runs with the same seeds and open-loop load;
  reported that a tuned allocator alone uses less memory (193 against 279 MiB). [M]
- Measured the full cost of the approach, 6.0% more CPU per request at the median, and traced
  about half of it to the sidecar's sampling. [L]

## Where the numbers come from

Environment for all: Apple M5 Pro, Linux 6.8 VM with 10 CPUs and 13.6 GiB, kind, Kubernetes 1.37.0, jemalloc 5.3.1. Commits and dates are in each raw file and in
[resume-metrics.json](../results/resume-metrics.json). Calculations are in [report.py](../bench/report.py), except P.

| | Experiment | Raw data | Calculation | Baseline | Reproduce | Limitations |
|---|---|---|---|---|---|---|
| **P** | Phase 1, experiment 1 | [exp1.json](../results/exp1.json) | Applied resizes of 20 per case; median time to apply | The same resize without a purge | `make exp1 phase1-report` | A synthetic service, one resize at a time |
| **M** | Memory by traffic pattern | [bench-memory.json](../results/bench-memory.json) | Time average of reserved memory with the sidecar; mean over patterns, median over 3 runs | Fixed request and limit of 768 MiB | `make benchmark-memory report` | Compressed time; traffic that suits resizing. 3 OOM kills with and 3 without Reclaim in the `fragment` pattern |
| **L** | Latency and CPU | [bench-latency.json](../results/bench-latency.json) | Change in the same repetition, median of 6 | Fixed size, no sidecar | `make benchmark-latency report` | Client and server on one machine. CPU varies from -1.1% to +16.7% |
| **E** | Endurance | [bench-reliability.json](../results/bench-reliability.json) | Operator's counters before and after | none | `make benchmark-reliability report` | One run with the default `Fixed` policy. `Follow` had failures |
| **S** | Scale | [bench-scale.json](../results/bench-scale.json) | Counters over 90 s at 130 pods | none | `make benchmark-scale report` | One node, small pods. Growth requests slowed to 1.2 s at the median |
| **F** | Fault injection | [bench-faults.json](../results/bench-faults.json) | Time until the expected state | none | `make benchmark-faults report` | One run per fault, in kind |
| **O** | Cost of readings and purges | [bench-overhead.json](../results/bench-overhead.json) | Percentiles of 3,000 readings; median of 5 purges | none | `make benchmark-overhead report` | Without TLS, in one container |
| **T** | Tests, code and chart | [tests](../operator/internal), [e2e](../test/e2e/e2e.py), [CI](../.github/workflows/ci.yml) | none | none | `make test`, `make install e2e` | |
| **D** | Debugging | [decision 0005](decisions/0005-operator-corrections.md), [history](../results/history) | none | none | none | |
