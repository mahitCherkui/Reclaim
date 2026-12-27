# How the benchmarks work

```bash
make install benchmark report
```

This takes about four hours. Each part can also run alone (`make help`). Some run only by name: `make benchmark-soak` (the endurance test for 2.5 hours), `make benchmark-hugepages` (what a purge returns with hugepages, 5 minutes), `make benchmark-purge-latency` (what requests feel during a purge, 7 minutes), `make benchmark-latency-defaults`
(the timings a policy has by default, about an hour) and `make benchmark-budget` (`cpuBudgetPercent`, about 35 minutes). `make benchmark-nodelimit` (about 15 minutes) creates its own cluster. Raw data goes to `results/bench-*.json` and holds the
commit, versions, hardware and `source_sha256`, a hash of all product code. Two results with the same hash measured the same code, committed or not. `make report` turns it into [performance.md](performance.md); nothing there is typed by hand.

## What is compared

| Name | Meaning |
|---|---|
| `fixed` | Request = limit = 768 MiB, default jemalloc. What many teams do today |
| `control` | A second `fixed`, in the latency benchmark only, to show how much two identical services differ |
| `fixed-tuned` | The same with `background_thread:true,dirty_decay_ms:1000` |
| `observe` | Reclaim attached but changing nothing: its cost without its benefit |
| `enforce` | Reclaim with `limitPolicy: Fixed`, the default, but **with the shortened timings below and without the limit per node**. `Memory with the default timings` measures the real defaults |
| `*-learned` | The same with `strategy: Learned` |
| `enforce-follow` | Reclaim with `limitPolicy: Follow` |
| `enforce-tuned` | Reclaim on tuned jemalloc. Little is left to purge, so this shows what a plain fast resizer would do. There is no approach that resizes default jemalloc without purging: [experiment 1](../results/phase1.md) measured that step alone |
| `vpa-*` | Vertical Pod Autoscaler, as shipped and with much shorter time constants |

## Rules

- All approaches run at the same moment with the same seeds, so they see the same noise. Each comparison is within a repetition.
- Tables show the median and the full range over runs. No run is dropped because of its result. Latency runs repeated because the computer was busy are kept in the raw file as `repeated`.
- Reserved memory is the largest of the requested, allocated and applied request, because that is what the scheduler counts, **plus the
  sidecar's request**, 16 MiB. A stuck shrink therefore still counts as reserved.
- *Above reservation* is the share of one-second samples in which the service used more than it had requested. It is the price of a
  tight reservation: harmless on a node with room, a reason for eviction on a full one.
- CPU is read from the node's cgroup files. Reading it with `kubectl exec` would start a process inside the measured container.
- The same work can take a different amount of CPU time in two identical pods, because cores and neighbors differ. The latency benchmark
  therefore runs `control`, a second copy of `fixed`, to show the size of that error, lets the approaches take turns going first, and repeats
  a run if other programs on the computer were busy. It also reads the CPU time of Reclaim's own threads directly, which has no such error.
- A run is refused if the computer slept or the operator restarted during it. Both have spoiled results here.
- A goal such as "under 2%" counts as met only if the whole 95% interval is under it. If only the middle is, the table says *not shown*. With fewer than ten runs the full range takes the place of the interval.
- The approaches in one latency repetition share ten CPUs. That is fair to compare, but absolute latencies would differ on a machine of their own.
- Load is open loop: latency is measured from the scheduled send time, so a stalled server is not hidden.
- Results of failed designs stay in [results/history](../results/history).

## What to keep in mind

- **`fixed` is generous.** 768 MiB is more than most patterns need. Part of the saving would also come from choosing a better fixed number, if anyone knew it in advance. The report calculates that and says how much is left.
- **Time is compressed.** Policies use a 15 s window and a 10 s cooldown instead of 5 and 2 minutes, the operator looks every 2 s instead of 5, and bursts come more often. The ratio is
  similar to production, but each cycle's fixed costs weigh more here. `benchmark-latency-defaults` measures how much more.
- **The traffic favours resizing.** Bursts of six times the live heap with quiet in between are the case Reclaim is for. A service with
  flat memory saves nothing and still pays for the sidecar.
- **Reserved is not saved money.** It becomes money only when other pods use the room. We report no currency amounts.
- **One laptop.** A Linux VM on an arm64 Mac, one node, one kernel. Absolute times will differ elsewhere.
- `burstd` is a synthetic server. Redis is the only real program tested.
