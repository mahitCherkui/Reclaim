# 0007: A CPU budget for shrinking

## Context

With the timings of the benchmark, Reclaim adds more CPU than the 2% that was the goal. Decision 0006 made watching cheap. What is left comes from the
shrinks themselves: purging, resizing, and faulting the memory in again at the next burst. No faster code removes that last part. It
depends on how often memory is given back, and how often that is worth it depends on the service and the machine.

## Choice

`cpuBudgetPercent` in the policy. After a purge the library reports three numbers, and the operator turns them into the earliest time of the next shrink:

- **Cost**: the CPU time of the purge, plus the bytes given back times the price of a page fault, which it measures on the spot by
  faulting in 4.5 MiB in nine batches and taking the median.
- **The service's CPU use** since the previous purge.
- wait = cost / (service's CPU x percent), with a floor of 1 millicore under the budget.

The wait is saved in the status, so it survives an operator restart, and a growth does not clear it. It is off by default.

## Alternatives

- **A longer default cooldown.** Simple, but the right value differs between a service that uses 5 cores and one that uses 0.05.
- **A fixed price per page.** Machines differ by several times, and virtual machines pay more.
- **Timing 64 faults.** The first version. The same purge was estimated at anything from 48 ms to 2 s, because one interruption spoils a single
  short timing, and typical values were low. A test compares the estimate with the measured cost of a real burst, and failed.

## Result

Measured in the [CPU budget test](../performance.md#cpu-budget): a burst every 20 s, 5 runs of 5 minutes.

| | Extra CPU | 95% interval | Reserved, MiB |
|---|---|---|---|
| No budget | +10.8% | 8.2 to 11.6 | 421 |
| `cpuBudgetPercent: 2` | +6.8% | 1.0 to 7.3 | 567 |
| `cpuBudgetPercent: 1` | +4.7% | 2.7 to 7.8 | 582 |

It moves the cost the right way, but the middle values stay well above the number given, even after allowing for watching. The estimate is too low for this service. It
counts the page faults, timed on one quiet thread, and not what several threads lose by faulting at the same time. That cause is a guess; we did not measure it.
We did not add a correction factor: one fitted to this benchmark would say nothing about other services.

So it stays off by default. The default timings do more: with them and a burst every 10 minutes the cost was +1.7% (0.7 to 2.9) with no budget at all.

## Tradeoff

- Memory stays reserved for longer after a burst. This is a trade of CPU for memory that the user sets.
- The estimate is for an undisturbed machine. On a busy one the real cost was several times higher.
- The cost assumes that all freed memory is needed again. For a service that has gone quiet for good this is too high, and it waits longer than it must.
- Watching is not in the budget.
