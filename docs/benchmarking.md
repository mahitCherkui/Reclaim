# How the benchmarks work

```bash
make install benchmark report
```

This takes about two hours. Each part can also run alone (`make help`). Raw data goes to `results/bench-*.json` and holds the
commit, versions and hardware. `make report` turns it into [performance.md](performance.md); nothing there is typed by hand.

## What is compared

| Name | Meaning |
|---|---|
| `fixed` | Request = limit = 768 MiB, default jemalloc. What many teams do today |
| `fixed-tuned` | The same with `background_thread:true,dirty_decay_ms:1000` |
| `observe` | Reclaim attached but changing nothing: its cost without its benefit |
| `enforce` | Reclaim with default settings (`limitPolicy: Fixed`) |
| `enforce-follow` | Reclaim with `limitPolicy: Follow` |
| `enforce-tuned` | Reclaim on tuned jemalloc. Little is left to purge, so this shows what a plain fast resizer would do |
| `vpa-*` | Vertical Pod Autoscaler, as shipped and with much shorter time constants |

## Rules

- All approaches run at the same moment with the same seeds, so they see the same noise. Each comparison is within a repetition.
- Tables show the median and the full range over runs. No run is dropped.
- Reserved memory is the largest of the requested, allocated and applied request, because that is what the scheduler counts, **plus the
  sidecar's 32 MiB**. A stuck shrink therefore still counts as reserved.
- Load is open loop: latency is measured from the scheduled send time, so a stalled server is not hidden.
- Results of failed designs stay in [results/history](../results/history).

## What to keep in mind

- **Time is compressed.** Policies use a 15 s window and a 10 s cooldown instead of 5 and 2 minutes, and bursts come more often. The ratio is
  similar to production, but each cycle's fixed costs weigh more here.
- **The traffic favours resizing.** Bursts of six times the live heap with quiet in between are the case Reclaim is for. A service with
  flat memory saves nothing and still pays for the sidecar.
- **Reserved is not saved money.** It becomes money only when other pods use the room. We report no currency amounts.
- **One laptop.** A Linux VM on an arm64 Mac, one node, one kernel. Absolute times will differ elsewhere.
- `burstd` is a synthetic server. Redis is the only real program tested.
