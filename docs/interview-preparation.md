# Interview guide

Read this with the code open. Every number here comes from [performance.md](performance.md) or [phase1.md](../results/phase1.md).
If a number is not there, do not say it.

## Pitches

**30 seconds.** Reclaim shrinks the memory of running C++ services on Kubernetes without restarting them. After a burst, jemalloc keeps
freed pages, so the container looks full and Kubernetes will not lower its memory: in my experiment 20 of 20 such resizes got stuck. Reclaim
asks the allocator to give the pages back first, checks that they are really gone, and then resizes. All 20 then applied, in 124 ms at the median. When
traffic returns, it grows the pod again.

**2 minutes.** Add: there are three parts. A C++ library is preloaded into the service, because only code in that process can
call its allocator. A C++ sidecar exposes it over gRPC with mutual TLS. A Go operator decides sizes and runs a state machine:
purge, verify, resize, cool down. Growing is the hard part: the agent checks usage 20 times a second and pushes an event the moment it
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
| Target | max(peak × 1.2, peak + growth × reaction time), raised to clear its own watermark | O(1) |
| Next state | Pure function of state and event | O(1) |
| Oscillation control | Cooldown doubles for each shrink soon taken back, up to 16× | O(1) |
| Backoff | 10 s doubling to 10 min | O(1) |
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

**7. What if the operator dies in the middle of a shrink?** Dead before the PATCH: nothing changed, the next one starts over. Dead after it: status says `Resizing` with a target and a previous size, so the next one finishes or undoes it. The e2e test kills it in mid-cycle.

**8. What does the finalizer do?** Deleting a policy restores every pod it changed before the policy disappears. If the operator is down, deletion waits.

**9. How do you avoid fighting with VPA or a person?** Pods with an active VPA are refused. A shrink carries `resourceVersion`, so a concurrent change makes it fail. A size we did not set is accepted and starts a cooldown.

**10. Why is growth not conditional on `resourceVersion`?** A conflict would delay it, and a late growth is the dangerous case. Too much memory for a while is not.

**11. Why leader election?** Two operators would purge and resize the same pod. After a crash the standby waits for the lease to run out, so growth pauses for up to about 15 seconds.

### Allocator and kernel

**12. What are dirty and muzzy pages?** Dirty: freed by the application, still backed by memory. Muzzy: given to the kernel with `MADV_FREE`, which takes them only under pressure, so they still count. A purge returns both.

**13. Why not set `dirty_decay_ms:0`?** It holds the least memory, but used about 2.5 to 3 times the CPU in experiment 2 because every burst has to fault its pages in again.

**14. Does tuned jemalloc make Reclaim pointless?** For *used* memory it is better, and I say so. It does not change the request. Best is both.

**Follow-up: so what beats Reclaim?** Tuned jemalloc plus a VPA with its time constants cut to a minute. It reserved less in both patterns I compared. That is not how VPA is meant to run, but it is
simpler, and I would try it first wherever I may set `MALLOC_CONF`.

**15. What does a purge cost?** The walk itself, then page faults when the memory is used again. See the overhead table in performance.md.

**16. Why can fragmentation defeat it?** A page can be returned only when nothing on it is live. One small object keeps it.

**17. Why ask jemalloc for its page size?** On arm64 it was built with 64 KiB pages while the kernel uses 4 KiB. Assuming 4 KiB would have been wrong by 16 times.

**18. Why does page cache matter?** The kubelet compares raw usage, including cache a purge cannot free. So I verify against `memory.current`, not against my own estimate.

### C++

**19. Why must the library not allocate?** It would change the heap it measures, and could deadlock if it ran while the host held an allocator lock. It uses static storage and fixed buffers.

**20. How do you keep the host's signal handlers off your thread?** All signals are blocked before `pthread_create`, the thread inherits that, and the caller's mask is put back.

**21. What happens on `fork()`?** Only the calling thread survives. The child closes the inherited descriptors and starts its own thread, which waits a second before binding, so a child that calls `exec` right away leaves no socket.

**22. Why an `eventfd` to stop?** It wakes `poll` at once and works like any other descriptor. No timeouts, no signals.

**23. How is the socket protected?** `fchmod(0)` before `bind`, then `chmod 0660`. There is no moment when others could connect.

**24. How did you test for memory errors?** ASan, UBSan, LSan, TSan, and a fuzzer on the protocol parser.

**25. Why is `Purge` idempotent?** gRPC calls can time out after they worked. The same request ID returns the stored answer.

### Go and concurrency

**26. Which goroutines touch a pod?** The reconcile worker and the watch. One mutex per pod protects its state. No lock is held during a purge.

**27. What if a growth arrives in the middle of a purge?** The growth changes the state's `Since`. When the purge returns, `perform` sees another `Since` and drops the rest of the shrink.

**28. Why a pure state machine?** It has no clock and does no I/O, so a property test can send it random event sequences and check invariants, such as never leaving the bounds.

**29. How do you test the controller without a cluster?** A fake API client, a fake kubelet that applies or refuses resizes, a fake agent and a fake clock. The real thing is covered by the e2e test on kind.

### Judgement

**30. What was wrong with your first idea?** I expected purging on demand to beat tuned jemalloc. It did not, so by my own rule the answer was no-go. I then asked what tuning cannot do.

**31. When should somebody not use this?** Flat memory, no jemalloc, or memory that is mostly page cache or live data. Also if nothing will use the freed room.

**32. What is the most dangerous part?** `Follow`: limit equals request, so memory allocated in milliseconds beats any control loop. It is documented and not the default.

**33. What did it cost?** 6.0% more CPU per request at the median; my goal was under 2%. p99 latency did not change. Average reserved memory fell 29.8%; my goal was 30%.

**34. How do you stop oscillation?** Hysteresis (a shrink must save 10%), a target that clears its own growth watermark, a cooldown after both directions, and a penalty that doubles.

**35. Reserved memory went down. Did you save money?** Not by itself. Someone must use the room: more pods per node, or fewer nodes. I measured reserved memory and say only that.

**36. What would you do at 10,000 pods?** See below.

**37. Why no machine learning?** A maximum over a window can be explained during an incident, and fast growth covers what it misses.

**38. How do you know your benchmarks are fair?** All approaches run at the same time with the same seeds, the sidecar's memory is charged to Reclaim, a stuck shrink counts as reserved, nothing is dropped, and the strongest competing setup is included.

## Bugs worth telling

- **Killed in the middle of a burst.** The first prototype had no cooldown after growth, so it shrank between two halves of one burst. The results are still in [results/history](../results/history).
- **28 MiB needed, 67 allocated.** jemalloc counts pages the kernel never backed. A timeline that looked slightly wrong led to it. [Decision 0005](decisions/0005-operator-corrections.md).
- **Noise that looked like a flood.** Two readings 50 ms apart turned a wobble into a steep climb.
- **A benchmark that passed too easily.** Every fault test passed at first, and "API server frozen" recovered in 0.0 s. That measured an old status, not a recovery. The test now proves that the server is down and waits for a new reaction.
- **An OOM kill that nobody reported.** The endurance test showed one restart and no OOM kill. The kernel log disagreed: containerd had missed the event, so Kubernetes said only "exit code 137". The operator now treats that as an OOM kill.
- **The server that listened on port 0.** Kubernetes sets `BURSTD_PORT` for a Service called `burstd`, and my program read a variable of that name.

## Tradeoffs

| Chosen | Instead of | Because | Price |
|---|---|---|---|
| Sidecar | Node agent | No host privileges | 32 MiB reserved per pod |
| `LD_PRELOAD` | Linking a library | No rebuild | Dynamic linking required |
| Request only | Request and limit | No OOM kill in a burst | The node can come under pressure |
| Window maximum | Forecast | Can be explained | Reacts, does not anticipate |
| Status | Database | Nothing else to run | About 2,000 pods per policy |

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
