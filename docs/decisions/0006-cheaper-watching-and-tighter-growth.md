# 0006: Watch usage from inside the service, and grow only as far as needed

## Context

The first full benchmark missed two of its goals: average reserved memory fell 29.8% (goal 30%) and CPU per request rose
6.0% (goal under 2%). The data of those runs is in `results/history` (`bench-memory-v2.json`, `bench-latency-v1.json`).

- **CPU.** The agent asked the library for usage 20 times a second. Each time it listed the socket directory and made a round
  trip, and the library opened three files. Measured per thread, nearly all of the cost was waking up, not work.
- **Memory.** Every growth in the recorded timelines went straight to `maxMemory`, 768 MiB, while usage peaked at 480 to 690 MiB.
  Sizing for the speed of a burst protects a container whose *limit* moves. With `Fixed` the limit never moves, so the
  extra room protected nothing and was reserved for a whole window and cooldown.

## Choice

1. The library watches by itself. The agent subscribes once with `kWatch(threshold, interval, period)`. The library's own thread then
   reads `memory.current` once per interval, sends one message when usage crosses the threshold, and full statistics once a second.
   The last check of each second and the statistics share one wake-up.
2. The operator uses those statistics and asks for its own only when they stop coming.
3. The interval is 50 ms with `Follow`, where a late growth can get the container killed, and 250 ms with `Fixed`, where it
   only delays a reservation. Without a watermark there is no check between the statistics.
4. With `Fixed` a growth goes to the size that covers the largest need of the last 10 to 20 windows, or a fifth more than now if
   that is larger, and again if that proves too small. `Follow` still overshoots on purpose.
5. The sidecar requests 16 MiB instead of 32, with the limit still at 32. Its measured peak was 6.2 MiB.

## Alternatives for watching

One service with steady traffic, all options at the same moment, watching only, no TLS and no cluster. CPU milliseconds per second:

| Option | Library | Agent | Sum |
|---|---|---|---|
| The library waits, the agent asks again every 250 ms and for statistics every second | 0.43 | 0.58 | 1.01 |
| The same, but the agent's wait lasts until the next statistics are due | 0.33 | 0.36 | 0.69 |
| **The library pushes, checking every 250 ms** (chosen) | 0.26 | 0.33 | 0.59 |
| The library pushes, checking once a second | 0.14 | 0.31 | 0.45 |

This is one run of a throwaway script on a computer in use, good enough to choose but not a published result. Checking once a second would save
another 0.14 ms per second and make every growth up to four times later. That is not worth it by default.

Rejected without building them: pressure stall triggers and `memory.high` events, because a container cannot write to its own cgroup files; and
statistics only when usage changes, because a burst that reuses freed pages does not change usage at all.

**Purging only some arenas** was considered to save page faults. Steady traffic of 1,000 requests a second got back only 12 MiB of pages after a purge, while the next
300 MiB burst faulted in 300 MiB. Those faults are the price of having given the memory back, whatever is purged.

## Tradeoff

- A new burst that is larger than anything recent takes several growth patches instead of one. Later bursts take one.
- With `Fixed` a pod can use more than it reserves for up to a quarter of a second longer. The memory benchmark
  reports how often usage was above the reservation.
- Bursts shorter than 250 ms may never be seen with `Fixed`. They stay within the limit, so nothing is killed.

## Found on the way

Two of these are regressions, each caught by a test on a real cluster and not by the unit tests of that moment. Both now have one.

**The brake.** Growing in steps broke the oscillation penalty: each step counted as another shrink taken back at once, so one ordinary burst
could stretch the next cooldown up to 16 times. The end-to-end test caught it. Now only the first growth after a shrink counts.

**A cost booked on the wrong account.** The CPU of the library's thread counts as the service's own, so it first looked as if only the sidecar cost anything.
Reading that thread's CPU time directly showed that it used more than the sidecar.

**A watch that saw nothing wrong.** The agent used to list the sockets before every check. The first version of the new watch kept its open
connection instead. When a socket disappeared, heartbeats went on while readings and purges failed, so the operator never gave the pod
its memory back. The fault test "library unreachable" caught it. The agent now looks for the sockets once per heartbeat.
