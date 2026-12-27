# Interview guide

Read this with the code open. Every number here comes from [performance.md](performance.md), [phase1.md](../results/phase1.md) or a linked decision.
If a number is not there, do not say it.

## Pitches

**30 seconds.** Reclaim shrinks the memory of running C++ services on Kubernetes without restarting them. After a burst, jemalloc keeps
freed pages, so the container looks full and Kubernetes will not lower its memory limit: in my experiment 20 of 20 such resizes got stuck. Even a lower request would only be a promise that the service does not keep. Reclaim
asks the allocator to give the pages back first, checks that they are really gone, and then resizes. All 20 then applied, in 124 ms at the median. When
traffic returns, it grows the pod again.

**2 minutes.** Add: there are three parts. A C++ library is preloaded into the service, because only code in that process can
call its allocator. A C++ sidecar exposes it over gRPC with mutual TLS. A Go operator decides sizes and runs a state machine:
purge, verify, resize, cool down. Growing is the hard part: the library checks usage several times a second, and the agent pushes an event the moment it
passes 80% of the request. By default only the *request* moves, because that is what the scheduler reserves; the limit stays high, so a sudden burst cannot
kill the pod. My first hypothesis was wrong: jemalloc tuned to release pages after one second holds less memory than
purging on demand. I kept that result, and changed the question to *reserved* memory, which allocator tuning cannot change.

**5 minutes.** Add, in this order: experiment 1 and the kubelet check behind it; the failed hypothesis; `Fixed` against `Follow` and why
`Follow` still gets pods killed; write-ahead of original sizes for crash safety; one bug from the list below, told as a story; the benchmark table,
including the rows where Reclaim loses.

## System design in one page

1. **Requirements.** Lower the reserved memory of bursty services. Never restart them. Fail towards more memory.
2. **Constraint that shapes everything.** The allocator is private to the process, and the kubelet only looks at the cgroup. So something must live in the process.
3. **Data flow.** Library → Unix socket → sidecar → gRPC → operator → API server → kubelet → cgroup. See [architecture.md](architecture.md).
4. **Two loops.** A slow one for shrinking (level-triggered reconcile) and a fast one for growing (a server-pushed stream).
5. **State.** In the custom resource's status. No database.
6. **Scale limits.** One reconcile per policy, one stream per pod, one status object per policy.

## Where things are

| Topic | File |
|---|---|
| State machine | [machine.go](../operator/internal/machine/machine.go) |
| Target size, window maximum | [policy.go](../operator/internal/policy/policy.go) |
| Per-pod work, growth, locking | [tracker.go](../operator/internal/controller/tracker.go) |
| Reconcile, status, finalizer | [reconciler.go](../operator/internal/controller/reconciler.go) |
| Resize patch, reading kubelet conditions | [pods.go](../operator/internal/controller/pods.go) |
| In-process server, no allocation, signals, fork | [server.cc](../cpp/libreclaim/server.cc), [preload.cc](../cpp/libreclaim/preload.cc) |
| Talking to jemalloc | [jemalloc.cc](../cpp/libreclaim/jemalloc.cc) |
| Purge idempotency, pressure stream, authorization | [service.cc](../cpp/agentd/service.cc) |
| Fake kubelet and agent for tests | [harness_test.go](../operator/internal/controller/harness_test.go) |

## Algorithms and their cost

| What | How | Cost |
|---|---|---|
| Peak over a window | Monotonic queue: a new sample removes all smaller ones behind it | Amortised O(1) per sample, O(n) worst-case space |
| Target | peak × 1.2, raised to clear its own watermark. With `Follow` at least peak + growth × reaction time | O(1) |
| Growth | `Fixed`: enough for the largest recent burst, at least a fifth more. `Follow`: 1.5× or ten seconds of growth | O(1) |
| Next state | Pure function of state and event | O(1) |
| Oscillation control | Cooldown doubles for each shrink soon taken back, up to 16× | O(1) |
| Backoff | 10 s doubling to 10 min | O(1) |
| When to shrink, `Learned` | Ski rental with the pod's own past quiet periods, given that the present one has already lasted this long | O(100) per sample, sorting up to 64 numbers per size to decide |
| Trend of a leak | Mann-Kendall test and Theil-Sen slope over 64 lows, corrected for lows that resemble their neighbours | O(64²) every 30 s |
| Joint peak of a node | Ring of time buckets, each with the highest sum of the pods on the node | O(pods) per sample |
| Purge | `arena.4096.purge` walks all arenas and gives dirty pages to the kernel | Grows with dirty pages |

## Questions

### Kubernetes

**1. What happens when you lower a memory limit below current usage?** The API server accepts it. The kubelet compares usage with the new limit, refuses, and the pod
stays at `PodResizeInProgress` with an error. The old amount stays reserved. It is not killed. If you write the cgroup file directly, it *is* killed: 20 of 20 in experiment 1.

**2. Why doesn't the kernel take the pages back itself?** They are anonymous memory. The kernel does not know that the allocator considers them free. Without swap it has nowhere to put them.

**3. Request or limit?** The scheduler counts requests. The kernel enforces limits. Lowering the request frees room for other pods; the limit only decides when you get killed.

**4. How do you know a resize was applied?** A successful PATCH means the API server agreed. I compare the container's status with the spec and read the resize conditions. Only then is it done.

**5. Why level-triggered?** Events get lost and operators restart. Each reconcile looks at what is, not at what happened, so a missed event only costs time.

**6. Why keep state in status, which is supposed to be rebuildable?** Most of it is. The original size is not: after a shrink the pod no longer shows it. It is written *before* the first change.

**7. What if the operator dies in the middle of a shrink?** Dead before the PATCH: nothing changed, the next one starts over. Dead after it: status says `Resizing` with a target and a previous size, so the next one finishes or undoes it. An old leader that wakes up cannot do harm: each patch names the memory it expects to find, and the API server refuses it otherwise. The e2e test kills it in mid-cycle.

**8. What does the finalizer do?** Deleting a policy restores every pod it changed before the policy disappears. If the operator is down, deletion waits.

**9. How do you avoid fighting with VPA or a person?** Pods with an active VPA are refused. Every patch names the size it expects to find, so a concurrent change of the size makes it fail. A size we did not set is accepted and starts a cooldown.

**10. Why not use `resourceVersion` for that?** It changes with every update of the pod, also ones that have nothing to do with memory, so growth would fail for no reason just when it matters. A JSON Patch with a `test` of the old size fails only
if the size itself changed. Growth was unconditional at first, until a review showed that a paused old leader could then *shrink* a pod with an outdated growth. [Decision 0014](decisions/0014-fenced-resizes.md).

**11. Why leader election?** Two operators would purge and resize the same pod. After a crash the standby waits for the lease to run out, so growth pauses for about 15 seconds. I measured between 15 and 18 s. With `Fixed` the service can still use memory up to its limit in that time.

### Allocator and kernel

**11b. What happens if every pod bursts at once?** If the nodes have the room, all grow. If not, the kernel kills some. I tested it: nodes that fit 9 pods ran 15, and when all burst beyond the nodes' memory, the kernel killed several. That is the price of overcommitment, so you must keep room for simultaneous bursts. I then added a limit on what may be freed per node: 1 pod lost in 12 such bursts instead of 17 in 4, but 12 pods ran instead of 15. The first version of that test missed a pod that Kubernetes had evicted; the kernel log showed that the counts were wrong.

**12. What are dirty and muzzy pages?** Dirty: freed by the application, still backed by memory. Muzzy: given to the kernel with `MADV_FREE`, which takes them only under pressure, so they still count. A purge returns both.

**13. Why not set `dirty_decay_ms:0`?** It holds the least memory, but used about 2.5 to 3 times the CPU in experiment 2 because every burst has to fault its pages in again.

**13b. By default you lower only the request, and nothing blocks that. So why purge?** Because without it the smaller request is not true: the service still holds the memory, and a node full of such pods runs out. Usage above the request is also what
Kubernetes looks at when it picks pods to evict. On tuned jemalloc there is little left to purge, and `enforce-tuned` saves the same as `enforce`: there Reclaim is only a fast, careful resizer. The stuck resizes of experiment 1 were shrinks of the *limit*, which only `Follow` does.

**14. Does tuned jemalloc make Reclaim pointless?** For *used* memory it is better, and I say so. It does not change the request. Best is both.

**Follow-up: so what matches Reclaim?** Tuned jemalloc plus a VPA with its time constants cut to a minute. It reserved about as little in both patterns I compared, and slightly less in an earlier run. That is not how VPA is meant to run, but it is
simpler, and I would try it first wherever I may set `MALLOC_CONF`.

**15. What does a purge cost?** The walk itself, then page faults when the memory is used again. See the overhead table in performance.md.

**16. Why can fragmentation defeat it?** A page can be returned only when nothing on it is live. One small object keeps it.

**17. Why ask jemalloc for its page size?** On arm64 it was built with 64 KiB pages while the kernel uses 4 KiB. Assuming 4 KiB would have been wrong by 16 times.

**18. Why does page cache matter?** With `Follow` the kubelet compares the new limit with raw usage, including cache a purge cannot free, so I verify against `memory.current`. With `Fixed` the limit does not move, so only cache that the kernel cannot drop at once counts.

### C++

**19. Why must the library not allocate?** It would change the heap it measures, and could deadlock if it ran while the host held an allocator lock. It uses static storage and fixed buffers.

**20. How do you keep the host's signal handlers off your thread?** All signals are blocked before `pthread_create`, the thread inherits that, and the caller's mask is put back.

**21. What happens on `fork()`?** Only the calling thread survives. The child closes the inherited descriptors and starts its own thread, which waits a second before binding, so a child that calls `exec` right away leaves no socket.

**22. How does another thread wake yours?** Through a pipe that `poll` watches. It used to be an `eventfd`, until a reviewer asked what happens if the service closes all descriptors, as daemons do when they start. Before each use the library now checks that a descriptor
still leads to the same inode. All `eventfd`s share one inode, so they cannot be told apart. Pipes can.

**22b. Why a second thread during a purge?** Purging gigabytes can take a second. On one thread, a burst in that second would go unnoticed. The thread exists only as long as the purge.

**23. How is the socket protected?** `fchmod(0)` before `bind`, then `chmod 0660`. There is no moment when others could connect.

**24. How did you test for memory errors?** ASan, UBSan, LSan, TSan, and a fuzzer on the protocol parser.

**25. Why is `Purge` idempotent?** A connection can break after the purge has run but before the answer arrives. The client then asks again with the same request ID and gets the stored answer. A call that merely times out is not repeated: the operator restarts the cycle later with a new ID, and the minimum interval between purges keeps that from doing harm.

### Go and concurrency

**26. Which goroutines touch a pod?** The reconcile worker and the watch. One mutex per pod protects its state. No lock is held during a purge.

**27. What if a growth arrives in the middle of a purge?** The growth changes the state's `Since`. When the purge returns, `perform` sees another `Since` and drops the rest of the shrink.

**28. Why a pure state machine?** It has no clock and does no I/O, so a property test can send it random event sequences and check invariants, such as never leaving the bounds.

**29. How do you test the controller without a cluster?** A fake API client, a fake kubelet that applies or refuses resizes, a fake agent and a fake clock. The real thing is covered by the e2e test on kind.

### Judgement

**30. What was wrong with your first idea?** I expected purging on demand to beat tuned jemalloc. It did not, so by my own rule the answer was no-go. I then asked what tuning cannot do.

**31. When should somebody not use this?** Flat memory, no jemalloc, or memory that is mostly page cache or live data. Also if nothing will use the freed room.

**32. What is the most dangerous part?** `Follow`: limit equals request, so memory allocated in milliseconds beats any control loop. It is documented and not the default.

**33. What did it cost?** It depends on how often memory is given back. With a burst every 20 s it was 4.5% more CPU per request in 1-minute runs (95% interval 2.6 to 8.2) and 9.8% in 5-minute runs; my goal was under 2%. With the default timings and a burst every 10 minutes it was 0.9% (0.3 to 2.1), so close, but not proven to be under 2%. Average reserved memory fell 41.6% with shortened timings; my goal was 30%. With the default timings it was 39% for an idle service, 25% with a burst every ten minutes, and nothing for a busy one. p99 latency did not change: +0.0% (-1.2 to 1.3) in the 1-minute runs. Because purges are rare in such a run, I also measured only the requests that overlap one: no difference with 120 purges per size, though a smaller first run had suggested one.

**33b. Why can't you make that CPU cost zero?** Watching is cheap: Reclaim's threads used 0.9% in the short test when they only watch. The rest is the service's own page faults when it takes the memory back, and faster code cannot remove them. You can only give memory back less often. Tuned jemalloc has a similar cost without Reclaim: 6.8% under the burst every 20 s, 0.7% with one every 10 minutes. `cpuBudgetPercent` spaces the shrinks by their estimated cost. It helped, from 9.8% to 2.6% with a budget of 2, but 4.1% with a budget of 1: five runs each cannot tell those apart, and the estimate behind it is too low ([decision 0007](decisions/0007-cpu-budget.md)).

**34. How do you stop oscillation?** Hysteresis (a shrink must save 10%), a target that clears its own growth watermark, a cooldown after both directions, and a penalty that doubles.

**35. Reserved memory went down. Did you save money?** Not by itself. Someone must use the room: more pods per node, or fewer nodes. I measured reserved memory and say only that.

**36. What would you do at 10,000 pods?** See below.

**37. Why no machine learning?** A maximum over a window can be explained during an incident, and fast growth covers what it misses. I built the strongest simple alternative, which learns from past quiet periods, and compared it with a shorter fixed wait. The shorter wait gives most of the gain, so learning is optional.

**37b. What did you build and throw away?** A learned safety margin. A reviewer showed that it changed almost nothing and silently overrode the user's setting. Also purging only part of the free pages: the simulator showed little gain, so it was never built.

**37c. How far do you trust your simulator?** As far as its check against recorded cluster runs goes; the error for each run is in [simulation.md](simulation.md). It runs the operator's real decision code and only models the service, the kubelet and time. I use it to compare, not to claim.

**37d. Is a possible leak a leak?** No. It is a trend in the memory the application holds even when quiet. A cache that fills slowly looks the same. So it only informs, and never triggers anything.

**37e. What does the guard not solve?** It cannot know why latency is bad. It gives memory back in any case, because that is harmless if Reclaim was not the cause.

**38. How do you know your benchmarks are fair?** All approaches run at the same time with the same seeds, the sidecar's memory is charged to Reclaim, a stuck shrink counts as reserved, nothing is dropped, and the strongest competing setup is included.

## Bugs worth telling

- **Killed in the middle of a burst.** The first prototype had no cooldown after growth, so it shrank between two halves of one burst. The results are still in [results/history](../results/history).
- **28 MiB needed, 67 allocated.** jemalloc counts pages the kernel never backed. A timeline that looked slightly wrong led to it. [Decision 0005](decisions/0005-operator-corrections.md).
- **A fix that broke the brake.** Growing in steps instead of one jump saved memory, but the state machine counted each step as another
  failed shrink and stretched the cooldown up to 16 times. Unit tests passed; the end-to-end test failed. One shrink now counts once.
- **Healthy heartbeats from a broken agent.** Keeping one connection open made watching cheap, but it outlived the socket it came from: heartbeats
  went on while purges failed. A fault test caught it. A health signal must depend on the thing it vouches for.
- **Measuring the wrong build.** My CPU comparison showed no gain, because a separate benchmark image still held the old agent. Running
  the old and new builds side by side, per thread, showed it.
- **The laptop that fell asleep.** One day's benchmarks failed in ways that made no sense. The Mac had slept in the middle of them. The scripts now refuse such runs. They also refuse a run
  in which the operator restarted, and that check was wrong once itself: Linux derives a start time from the clock, and the clock had been corrected.
- **The sidecar that took its service down.** My fault test asked the pod directly and saw nothing. Asked through the Service, a crashed sidecar cost up to 28 seconds, because Kubernetes counts it for readiness. The test had looked in the wrong place.
- **Two mistakes about fragments.** The operator misnamed them on the cluster. My first explanation was that the test was wrong, from a calculation. Measuring showed that the calculation was wrong and the operator too.
- **Noise that looked like a flood.** Two readings 50 ms apart turned a wobble into a steep climb.
- **A benchmark that passed too easily.** Every fault test passed at first, and "API server frozen" recovered in 0.0 s. That measured an old status, not a recovery. The test now proves that the server is down and waits for a new reaction.
- **An OOM kill that nobody reported.** An early endurance test showed one restart and no OOM kill. The kernel log disagreed: containerd had missed the event, so Kubernetes said only "exit code 137". The operator now treats that as an OOM kill.
- **The server that listened on port 0.** Kubernetes sets `BURSTD_PORT` for a Service called `burstd`, and my program read a variable of that name.

## Tradeoffs

| Chosen | Instead of | Because | Price |
|---|---|---|---|
| Sidecar | Node agent | No host privileges | 16 MiB reserved per pod |
| `LD_PRELOAD` | Linking a library | No rebuild | Dynamic linking required |
| Request only | Request and limit | No OOM kill in a burst | The node can come under pressure |
| Window maximum as the default | Learning | Can be explained | Reacts, does not anticipate. `Learned` is there to choose |
| Status | Database | Nothing else to run | 1,000 pods per policy |

## At a larger scale

What breaks first is at the API server, not in the operator: see the scale table in performance.md for growth latency when all pods burst at once. In order, I would: split pods over several
operators by namespace; sample less often and let agents push only changes; move per-pod state out of one status object; and limit how many pods may shrink per node, so that they do not all need memory back together.

## What I learned

- Write down what would prove you wrong before you measure.
- The interesting failures were between systems: kubelet and allocator, API acceptance and kubelet application.
- Look at timelines, not only averages.
- A test that cannot fail is worse than no test.

## To study

cgroup v2 memory files · jemalloc arenas and decay · in-place pod resize (KEP-1287) · controller-runtime caches and work queues · gRPC streaming and deadlines · mutual TLS · open-loop load and coordinated omission.
