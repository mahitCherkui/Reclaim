# Resume bullets

Every number is measured and listed with its source [below](#where-the-numbers-come-from). Four rules before you use one:

1. Only claim what you can explain. [interview-preparation.md](interview-preparation.md) has the questions. Say openly that you built this with an AI assistant if asked.
2. Keep the setting: a benchmark on one laptop. Never write "in production" or a dollar amount.
3. If you compare it with VPA or tuned jemalloc, also say where they win: see [the notes](performance.md#reading-the-results).
4. If you rerun the benchmarks, update the numbers.

## Software engineering

- Built a Kubernetes memory autoscaler in C++20 and Go that shrinks running services without restarts;
  all 11,241 shrinks sent to Kubernetes were applied, with 0 restarts, in a 2.4-hour stress test on 24 pods with shortened timings. [E]
- Designed the resize logic as a pure state machine and tested it with random event sequences, a fake clock and a
  fake kubelet; an end-to-end test kills the operator in mid-cycle on a real cluster. [T]
- Wrote benchmarks that disproved my first hypothesis, kept the result in the repository and changed the design;
  the final version reserved 41.6% less memory than fixed sizing across 7 compressed traffic patterns, and 39%, 25% and
  -2% with default timings for idle, periodic and constantly busy services. [M] [U]

## Backend

- Built a gRPC sidecar in C++ with mutual TLS, idempotent purges and a server-streamed pressure signal;
  one full memory reading takes 148 µs at the median and 211 µs at p99, measured without TLS. [O]
- Kept p99 latency within 5% of an unmanaged service at 1,000 requests a second while memory was freed every 20 s;
  4.5 million requests across five configurations with none failed. [L]
- Made purges safe to retry with request IDs, so that a call repeated after a broken connection gets the
  first answer instead of a second purge; 11,246 shrink cycles in 2.4 hours completed without a failed purge. [E] [T]

## Infrastructure

- Cut the memory a bursty service reserves by 47.6%, and by 68.6% once it goes idle, by returning
  allocator pages before each in-place pod resize. [M]
- Packaged the system as a Helm chart with least-privilege RBAC, non-root containers and generated TLS
  certificates; one command creates a cluster with operator, Prometheus, Grafana and a demo. [T]
- Found why Kubernetes memory shrinks get stuck: 0 of 20 resizes applied after a burst, and 20 of 20
  once the allocator had been purged, at a median of 124 ms. [P]

## Distributed systems

- Made a Kubernetes operator crash-safe by saving original sizes before the first change; a replacement
  operator finished an interrupted resize 17 seconds after the crash with no failed request. [F]
- Combined a level-triggered reconcile loop with a push stream, so that pods grow within seconds of a burst;
  the median time until Kubernetes accepted a growth was 25 to 142 ms in six repeated runs with 24 pods. [R]
- Verified 30 of 30 fault scenarios, including a frozen API server, a network cut and an operator crash;
  with the default policy a probe every 100 ms failed only where the test killed the service itself. [F]

## Cloud

- Built a custom-resource API for memory policies on Kubernetes 1.37 with validation, safe defaults and
  conflict detection against the Vertical Pod Autoscaler. [T]
- Managed 130 pods with one operator using 0.27 CPU cores and 111 MiB, at 684 resizes a minute;
  no resize failed and no pod restarted. [S]
- Fitted 12 pods on three nodes that held 9, with a limit on how much may be freed per node; when all pods burst
  at once it lost 1 pod in 12 bursts, against 19 in 4 bursts without the limit. [K]
- Compared two resize policies under the same bursts and chose the safer default: 26 OOM kills when memory limits
  also shrink, against 3 when only requests do, the same 3 as without any resizing. [M]

## Site reliability

- Designed an autoscaler that fails towards more memory: lost agents, stuck resizes and OOM kills all
  restore the original size, checked by 30 injected fault scenarios. [F]
- Found that Kubernetes counts a sidecar's crash against the whole pod, which cut off a healthy service for up to 28 seconds;
  made the agent restart itself, after which 3 crashes caused no failed request. [T]
- Traced a container restart to an OOM kill that Kubernetes had not reported, using kernel and containerd
  logs; fixed the operator and the benchmark that had counted it as zero. [D]
- Wrote the dashboard, alerting guide, runbook and rollback procedure; deleting a policy restored
  the pod in 0.9 seconds, even after the operator had been down. [F]

## C++ systems

- Wrote a preloadable C++20 library that controls jemalloc inside unmodified programs, with its own thread,
  no heap allocation in its loop, and safe handling of signals and fork. [T]
- Returned 1 GiB of freed memory to the kernel in about 37 ms from inside a running process,
  without stopping it or changing its code. [O]
- Tested with AddressSanitizer, UndefinedBehaviorSanitizer, ThreadSanitizer and a protocol fuzzer in CI;
  the library is 212 KB and has no dependencies. [O] [T]

## Performance

- Built a detector that names why a container's memory grows with trend tests that ignore outliers; it found 6 of 6 leaks
  with no false alarm among 15 other services, after a cluster test exposed a flaw the unit tests had missed. [G]
- Found two sizing bugs by reading timelines instead of averages: jemalloc's counters included pages the
  kernel never backed, and readings milliseconds apart looked like steep growth. [D]
- Measured six configurations side by side over 126 runs with the same seeds and open-loop load;
  reported that a tuned allocator alone uses less memory (194 against 269 MiB). [M]
- Measured the CPU cost of the approach per request: 0.9% with default timings (0.3 to 2.1% over 5 runs), and 4.5 to 9.8%
  in a stress test that frees memory every 20 s, of which watching itself is about 1%; the rest is memory faulted in again. [L] [N] [B]

## Where the numbers come from

Environment for all: Apple M5 Pro, Linux 6.8 VM with 10 CPUs and 13.6 GiB, kind, Kubernetes 1.37.0, jemalloc 5.3.1. Commits and dates are in each raw file and in
[resume-metrics.json](../results/resume-metrics.json). Calculations are in [report.py](../bench/report.py), except P.

| | Experiment | Raw data | Calculation | Baseline | Reproduce | Limitations |
|---|---|---|---|---|---|---|
| **P** | Phase 1, experiment 1 | [exp1.json](../results/exp1.json) | Applied resizes of 20 per case; median time to apply | The same resize without a purge | `make exp1 phase1-report` | A synthetic service, one resize at a time |
| **M** | Memory by traffic pattern | [bench-memory.json](../results/bench-memory.json) | Time average of reserved memory with the sidecar; mean over patterns, median over 3 runs | Fixed request and limit of 768 MiB | `make benchmark-memory report` | Compressed time; traffic that suits resizing. 3 OOM kills with and 3 without Reclaim in the `fragment` pattern |
| **U** | Memory with the default timings | [bench-memory-defaults.json](../results/bench-memory-defaults.json) | As M, median of its runs | Fixed request and limit of 768 MiB | `make benchmark-memory-defaults report` | 13 minutes, few cycles per run |
| **L** | Latency and CPU | [bench-latency.json](../results/bench-latency.json) | Change in the same repetition, median of 15 | Fixed size, no sidecar | `make benchmark-latency report` | Client and server on one machine. 95% interval of the CPU change: 2.6 to 8.2% |
| **N** | The same with default timings | [bench-latency-defaults.json](../results/bench-latency-defaults.json) | As L, median of 5 | Fixed size, no sidecar | `make benchmark-latency-defaults report` | 5 runs, one burst every 10 minutes |
| **B** | The same in 5-minute runs, and with a CPU budget | [bench-budget.json](../results/bench-budget.json) | As L, median of 5 | Fixed size, no sidecar | `make benchmark-budget report` | 5 runs. The budget did not hold the cost to the number given |
| **E** | Endurance | [bench-soak.json](../results/bench-soak.json) | Operator's counters before and after | none | `make benchmark-soak report` | One run, 24 pods with the default `Fixed` policy. 4 pods with `Follow` in the same run had 12 OOM kills |
| **R** | Endurance, repeated | [endurance-repeats.json](../results/endurance-repeats.json) | Median per run, lowest and highest of 6 | none | `python3 bench/reliability.py --seconds 300`, six times | 3 of the 6 with an earlier build. A single run varies this much |
| **S** | Scale | [bench-scale.json](../results/bench-scale.json) | Counters over 100 s at 130 pods | none | `make benchmark-scale report` | One node, small pods. Growth requests slowed to 1.6 s at the median |
| **K** | Limit per node | [bench-nodelimit.json](../results/bench-nodelimit.json) and [e2e-nodes.json](../results/e2e-nodes.json) | Pods running and lost per burst | The same without the limit, and without Reclaim | `make e2e-nodes benchmark-nodelimit report` | One pod size and one limit, three kind nodes on one computer |
| **G** | Reasons for growth | [bench-diagnose.json](../results/bench-diagnose.json) | Verdict against the known cause | none | `make benchmark-diagnose report` | Fast synthetic growth; 2 of 3 cases of fragmentation were misnamed |
| **F** | Fault injection | [bench-faults.json](../results/bench-faults.json) | Time until the expected state | none | `make benchmark-faults report` | One run per fault, in kind |
| **O** | Cost of readings and purges | [bench-overhead.json](../results/bench-overhead.json) | Percentiles of 3,000 readings; median of 5 purges | none | `make benchmark-overhead report` | Without TLS, in one container |
| **T** | Tests, code and chart | [tests](../operator/internal), [e2e](../test/e2e/e2e.py), [CI](../.github/workflows/ci.yml) | none | none | `make test`, `make install e2e e2e-lifecycle` | The 28 seconds are from the run described in [0016](decisions/0016-the-sidecar-must-not-take-the-service-down.md) |
| **D** | Debugging | [decision 0005](decisions/0005-operator-corrections.md), [history](../results/history) | none | none | none | |
