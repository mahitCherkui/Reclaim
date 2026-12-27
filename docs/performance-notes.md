## Reading the results

**Where Reclaim helps.** With bursts and quiet periods it lowers reserved memory a lot: {memory[reserved_reduction_percent][idle]}% when a service goes idle after one burst,
{memory[reserved_reduction_percent][periodic]}% with a burst every 45 s. Over all traffic patterns the average is {memory[enforce_vs_fixed_percent]}%, and {memory[enforce_vs_fixed_percent_without_those]}% without the
patterns in which a container was killed. The goal was at least 30%.

**Where it helps little.** Memory that is really in use cannot be given back: {memory[reserved_reduction_percent][sustained]}% with sustained load, {memory[reserved_reduction_percent][growing]}% when the live heap grows.

**Where it saves nothing.** With the default timings, bursts that come more often than the window of five minutes keep the reservation at the maximum: {memory-defaults[reserved_mib][surge][enforce]} MiB with `surge` traffic, against
{memory-defaults[reserved_mib][surge][fixed]} without Reclaim. The difference is the sidecar's own request. The savings above come from shorter timings. With the default ones it was {memory-defaults[reduction_percent][periodic]}% with a burst every ten minutes and {memory-defaults[reduction_percent][idle]}% when idle, over 13 minutes, of which the first five save nothing.

**Where a second decides.** A growth soon after a shrink doubles the wait before the next shrink, so that a pod cannot oscillate. When the time between bursts is close to that limit, which is two cooldowns, the same traffic can end with
short waits or with ever longer ones. The [simulation](simulation.md) of `surge` traffic goes either way when a burst ends less than a second earlier. Pick a cooldown well below half the usual time between bursts.

**Where it loses.**

- **Used memory.** Tuned jemalloc alone holds {memory[used_mean_over_patterns_mib][fixed-tuned]} MiB on average, against {memory[used_mean_over_patterns_mib][enforce]} MiB with Reclaim on default jemalloc. If you only want
  to lower usage on the node, set `MALLOC_CONF` and stop there.
- **On tuned jemalloc the purge has little left to do.** `enforce-tuned` reserves {memory[reserved_mean_over_patterns_mib][enforce-tuned]} MiB and `enforce` {memory[reserved_mean_over_patterns_mib][enforce]} MiB. With tuning, the gain comes from
  resizing quickly. [Experiment 3](../results/exp3.md) found the same with a resizer that never purges. Reclaim's own contribution is that it works without changing the allocator's settings, and that it resizes in seconds.
- **A fast VPA on tuned jemalloc reserves about as little.** {vpa[idle][vpa-fast-tuned]} against {vpa[idle][enforce]} MiB when idle and {vpa[periodic][vpa-fast-tuned]} against {vpa[periodic][enforce]} MiB with periodic bursts. Both settings are open
  source and need no sidecar. In an [earlier run](../results/history/bench-vpa-v1.json) it reserved slightly less than Reclaim in both. It is not a supported way to run VPA: its time constants are cut from days to about a minute. As shipped, VPA changed nothing in ten minutes ({vpa[idle][vpa-default]} MiB).
  On default jemalloc the fast VPA reserved {vpa[idle][vpa-fast]} MiB when idle, because it does not make the allocator return memory, and {vpa[periodic][vpa-fast]} MiB with periodic bursts. Reclaim's sidecar
  reserves 16 MiB of its total. This comparison did not record how often a service used more than it had reserved.
- **`Follow` gets pods killed.** It was OOM killed {memory[oom_kills][enforce-follow]} times, and on average still reserved more ({memory[reserved_mean_over_patterns_mib][enforce-follow]} MiB) than `Fixed`, and in every traffic pattern. Use it only for Guaranteed pods whose
  bursts build up slowly.
- **CPU.** With a burst every 20 s Reclaim cost {latency[change_percent_median][enforce][cpu]}% more CPU per request in 1-minute runs and {budget[enforce][cpu_percent]}% in 5-minute runs. The goal was under 2%. Reclaim's own threads are {latency[own_threads_cpu_percent][enforce]}%, and {latency[own_threads_cpu_percent][observe]}% when it only watches. The rest is
  the service faulting in the memory that was given back, so the cost follows how often memory is given back. With the default timings and a burst every 10 minutes it was {latency-defaults[change_percent_median][enforce][cpu]}%
  (range of five runs {latency-defaults[change_percent_median][enforce][cpu_interval][0]} to {latency-defaults[change_percent_median][enforce][cpu_interval][1]}%), which is close to the goal but does not prove it. Tuned jemalloc without Reclaim cost {latency[change_percent_median][fixed-tuned][cpu]}% and {latency-defaults[change_percent_median][fixed-tuned][cpu]}% in the 1-minute and the default-timings test.
  `cpuBudgetPercent` lowers the cost but does not hold it to the number given: with a budget of 2% it was {budget[budget-2][cpu_percent]}%, with a budget of 1% {budget[budget-1][cpu_percent]}%, too few runs to tell those two apart. With 2% reserved memory rose from {budget[enforce][reserved_mib]} to {budget[budget-2][reserved_mib]} MiB.

**Requests during a purge.** Over a whole run a purge is too rare to move p99, so a second test looks only at requests that overlap one. After a 300 MiB burst their p99 was {purge-latency[300][purge][p99]} ms, against {purge-latency[300][no_purge][p99]} ms at the same point
without a purge, and {purge-latency[1000][purge][p99]} against {purge-latency[1000][no_purge][p99]} ms after 1000 MiB. A [first run](../results/history/bench-purge-latency-v1.json) with a quarter of the purges and other work on the computer had shown 8.75 against 2.67 ms for 300 MiB, so take small differences with care.

**Reclaim does not prevent OOM kills.** In the `fragment` pattern, default jemalloc outgrows the 768 MiB limit once per run, with or without Reclaim. Tuned jemalloc does not.

**Freed room is not spare room.** Reclaim let {nodes[capacity][pods_with]} pods run where {nodes[capacity][pods_without]} fit before. When all of them burst at once by more than the nodes had, the kernel killed some. Without Reclaim the other pods would
have waited for room and nobody would have been killed. This is the price of any overcommitment. Keep room for the bursts you expect at the same time.

**A limit per node makes this rare, not impossible, and costs density.** With `maxNodeSavingsPercent` at {nodelimit[limited][limit_percent]}, {nodelimit[limited][lost]} pod was lost in {nodelimit[limited][bursts]} bursts, against {nodelimit[none][lost]} in {nodelimit[none][bursts]} without it, but {nodelimit[limited][pods]} pods ran instead of {nodelimit[none][pods]}.
The loss was an eviction: the kubelet saw the node run low. Its replacement could not start for about five minutes, because Kubernetes keeps such a node closed to new pods. The bursts after it hit one pod less, which makes them easier.
The limit was chosen beforehand so that one pod less fits on each node. Other pod sizes will give other numbers. All other results on this page were measured without the limit, which is on by default: on a node full of pods, expect to save less.

**`Follow` can look safe.** Six repeats of the endurance test with bursts that build up over three seconds, the case it is meant for, ended with {repeats[follow_oom_kills][0]} to {repeats[follow_oom_kills][1]} OOM kills. The run of more than two hours had {soak[follow][oom_kills]}, and none with `Fixed`. In the memory benchmark there were {memory[oom_kills][enforce-follow]}. Do not read one clean run as proof.

**Growth slows when many pods burst together.** With {scale[pods]:.0f} pods bursting at the same moment on one node, a growth request took about {scale[grow_patch_s][0.5]:.2f} s at the median. That time runs
from the decision to the API server's answer and includes waiting for the pod's lock in the operator; we did not measure the two apart. With `Fixed` it only delays the reservation.

**Hugepages keep some memory back.** With jemalloc asking for hugepages everywhere, a purge left {hugepages[thp:always][purged_mib]:.0f} MiB resident instead of {hugepages[default][purged_mib]:.0f}. The kernel did not refill the holes while the service rested:
{hugepages[thp:always][rested_mib]:.0f} MiB five minutes later. Reclaim sizes the pod by what is really resident after the purge, so this costs savings, not safety.

**Redis returns memory by itself.** Its used memory is the same in every row, because it runs jemalloc's background thread. The saving there comes from resizing alone.
