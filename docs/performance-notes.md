## Reading the results

**Where Reclaim helps.** With bursts and quiet periods it lowers reserved memory a lot: {memory[reserved_reduction_percent][idle]}% when a service goes idle after one burst,
{memory[reserved_reduction_percent][periodic]}% with a burst every 45 s. Over all traffic patterns the average is {memory[enforce_vs_fixed_percent]}%, and {memory[enforce_vs_fixed_percent_without_those]}% without the
patterns in which a container was killed. The goal was at least 30%.

**Where it helps little.** Memory that is really in use cannot be given back: {memory[reserved_reduction_percent][sustained]}% with sustained load, {memory[reserved_reduction_percent][growing]}% when the live heap grows.

**Where it loses.**

- **Used memory.** Tuned jemalloc alone holds {memory[used_mean_over_patterns_mib][fixed-tuned]} MiB on average, against {memory[used_mean_over_patterns_mib][enforce]} MiB with Reclaim on default jemalloc. If you only want
  to lower usage on the node, set `MALLOC_CONF` and stop there.
- **On tuned jemalloc the purge has little left to do.** `enforce-tuned` reserves {memory[reserved_mean_over_patterns_mib][enforce-tuned]} MiB and `enforce` {memory[reserved_mean_over_patterns_mib][enforce]} MiB. With tuning, the gain comes from
  resizing quickly. [Experiment 3](../results/exp3.md) found the same with a resizer that never purges. Reclaim's own contribution is that it works without changing the allocator's settings, and that it resizes in seconds.
- **A fast VPA on tuned jemalloc reserves less.** {vpa[idle][vpa-fast-tuned]} against {vpa[idle][enforce]} MiB when idle and {vpa[periodic][vpa-fast-tuned]} against {vpa[periodic][enforce]} MiB with periodic bursts. Both settings are open
  source and need no sidecar. It is not a supported way to run VPA: its time constants are cut from days to about a minute. As shipped, VPA changed nothing in ten minutes ({vpa[idle][vpa-default]} MiB).
  On default jemalloc the fast VPA was worse than Reclaim when idle ({vpa[idle][vpa-fast]} MiB) and better with periodic bursts ({vpa[periodic][vpa-fast]} MiB). Part of Reclaim's gap is its sidecar (32 MiB); the rest is that it raises the
  request for every burst.
- **`Follow` gets pods killed.** It was OOM killed {memory[oom_kills][enforce-follow]} times, and on average still reserved more ({memory[reserved_mean_over_patterns_mib][enforce-follow]} MiB) than `Fixed`. It did better only on the growing heap. Use it only for Guaranteed pods whose
  bursts build up slowly.
- **CPU.** Reclaim cost {latency[change_percent_median][enforce][cpu]}% more CPU per request (median; the runs vary widely). The goal was under 2%. The sidecar's constant sampling is about half of it; purged pages that must be faulted
  in again are the likely rest.

**Reclaim does not prevent OOM kills.** In the `fragment` pattern, default jemalloc outgrows the 768 MiB limit once per run, with or without Reclaim. Tuned jemalloc does not.

**`Follow` can look safe.** In the endurance run below it had no OOM kill. An [earlier, identical run](../results/history) had one. Do not read one clean run as proof.

**Growth slows when many pods burst together.** With {scale[pods]:.0f} pods bursting at the same moment on one node, a growth request took about {scale[grow_patch_s][0.5]:.1f} s at the median. The time is
spent in the API server, not in the operator. With `Fixed` that only delays the reservation.

**Redis returns memory by itself.** Its used memory is the same in every row, because it runs jemalloc's background thread. The saving there comes from resizing alone.
