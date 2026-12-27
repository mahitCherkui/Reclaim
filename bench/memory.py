#!/usr/bin/env python3
"""Memory benchmark: how much memory each approach reserves and uses, per traffic pattern.

Arms
  fixed          request = limit = 768 MiB, default jemalloc
  fixed-tuned    the same with background_thread:true,dirty_decay_ms:1000
  observe        Reclaim attached in Observe mode (its cost without its benefit)
  enforce        Reclaim in Enforce mode, default jemalloc, limitPolicy Fixed
  enforce-follow the same with limitPolicy Follow (limit = request)
  enforce-tuned  Reclaim on tuned jemalloc. There is then little to purge, so this is close
                 to a plain fast usage-based resizer and shows what the purge itself adds
VPA has its own benchmark (vpa.py) because it works on a different time scale.

Reserved memory includes the 16 MiB the sidecar requests. Runs of one repetition share the node at the
same time, so all arms see the same noise. Latency from this benchmark is only a check;
use latency.py to compare it.

--default-timings uses the policy timings of the CRD instead of the short ones, with bursts every 10
minutes. Few cycles fit into such a run, but it shows what a user gets without tuning.
"""
import argparse
import itertools

from lib import *  # noqa: F403

ARMS = {"fixed": (None, ""), "fixed-tuned": (None, TUNED), "observe": ("Observe", ""), "enforce": ("Enforce", ""),
        "enforce-follow": ("Enforce", ""), "enforce-tuned": ("Enforce", TUNED)}
# Not part of the default comparison: they need longer runs, because they learn from earlier bursts.
LEARNED = {"enforce-learned": ("Enforce", ""), "enforce-follow-learned": ("Enforce", "")}
DEFAULT_ARMS = ",".join(ARMS)
ARMS |= LEARNED
# pattern: loadgen arguments. Peak memory is 64 MiB live plus the burst.
PATTERNS = {
    "periodic": ["-pattern=sparse", "-every=45s", "-burst-mb=400", "-hold-ms=3000"],
    "random": ["-pattern=random", "-burst-mb=400", "-hold-ms=2000"],
    "sustained": ["-pattern=train", "-burst-mb=400", "-hold-ms=1500"],
    "growing": ["-pattern=growing", "-burst-mb=400", "-hold-ms=1000"],
    "idle": ["-pattern=idle", "-burst-mb=400", "-hold-ms=3000"],
    "surge": ["-pattern=surge", "-burst-mb=600", "-hold-ms=1000"],
    "fragment": ["-pattern=fragment", "-burst-mb=400", "-hold-ms=1000"],
}


SLOW = {"periodic": ["-pattern=sparse", "-every=600s", "-burst-mb=400", "-hold-ms=3000"], "idle": PATTERNS["idle"], "surge": PATTERNS["surge"]}
UNSET = {"window": None, "cooldown": None, "resizeTimeout": None, "agentTimeout": None}  # null: the API server fills in the default


def needed(stats):
    """What the operator would call needed, in bytes: see policy.Usage.Needed."""
    used = max(0, stats["cgroup_current"] - stats["inactive_file"])
    return max(used - stats["dirty"] - stats["muzzy"], min(stats["allocated"], used))


def run_batch(runs, seconds, patterns, timings):
    names = {r: f"{r[0]}-{r[1]}-{r[2]}" for r in runs}
    for r, name in names.items():
        mode, conf = ARMS[r[0]]
        objects = workload(name, mode is not None, conf)
        if mode:
            objects.append(policy(name, mode, limitPolicy="Follow" if "follow" in r[0] else "Fixed",
                                  strategy="Learned" if r[0] in LEARNED else "Reactive", **timings))
        apply(*objects)
    wait_ready()
    sampler = Sampler()
    sampler.start()
    before = operator_metrics()
    apply(*[loadgen(name, [*patterns[r[1]], f"-seed={r[2] + 1}", "-rate=5", "-sample=1s", f"-duration={seconds}s"]) for r, name in names.items()])
    loads = {r: load_result(name, seconds + 90) for r, name in names.items()}
    after = operator_metrics()
    series = sampler.finish()
    # The operator counts since it started, which may include an earlier benchmark with the same names.
    grown = lambda metric, **labels: total(after, metric, **labels) - total(before, metric, **labels)  # noqa: E731
    out = []
    for r, name in names.items():
        load, s = loads[r], series[name]
        used = [(x["at_ms"] / 1000, x["stats"]["cgroup_current"] / MIB, (x["stats"]["dirty"] + x["stats"]["muzzy"]) / MIB) for x in load["samples"]]
        offset = load_started(name) - sampler.wall - sampler.start_at
        out.append(dict(arm=r[0], pattern=r[1], rep=r[2], reserved_avg=average(s), used_avg=average(used), held_avg=average(used, 2),
                        used_peak=max(u[1] for u in used), short=shortfall(used, s, offset, SIDECAR_MB if ARMS[r[0]][0] else 0), restarts=s[-1][2], pods_seen=len({x[3] for x in s}),
                        oom_kills=len(sampler.oom.get(name, ())), errors=load["errors"], work=load["work"], burst=load["burst"],
                        cpu_s=sum(load["samples"][-1]["stats"][k] - load["samples"][0]["stats"][k] for k in ("cpu_user_us", "cpu_sys_us")) / 1e6,
                        faults=load["samples"][-1]["stats"]["minor_faults"] - load["samples"][0]["stats"]["minor_faults"],
                        predicted={k: grown("reclaim_predictions_total", policy=name, result=k) for k in ("right", "wrong")},
                        shrinks=grown("reclaim_resizes_total", policy=name, direction="shrink", result="applied"),
                        shrinks_failed=sum(v - before.get((n, l), 0) for (n, l), v in after.items() if n == "reclaim_resizes_total" and ("policy", name) in l
                                           and ("direction", "shrink") in l and ("result", "applied") not in l),
                        grows=grown("reclaim_resizes_total", policy=name, direction="grow", result="applied"),
                        series=[(a, round(b)) for a, b, *_ in s], used=[(round(a, 1), round(b)) for a, b, _ in used],
                        need=[(round(x["at_ms"] / 1000, 2), round(needed(x["stats"]) / MIB, 1)) for x in load["samples"]], offset=round(offset, 1)))
    kubectl("-n", NS, "delete", "reclaimpolicies", "--all", "--timeout=60s")
    kubectl("-n", NS, "delete", "deploy,svc,pod", "--all", "--wait", "--timeout=90s")
    return out, dict(seconds=seconds, pods=len(runs), **operator_overhead(before, after, seconds))


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--reps", type=int, default=3)
    p.add_argument("--seconds", type=int, default=180)
    p.add_argument("--patterns", default="")
    p.add_argument("--default-timings", action="store_true")
    p.add_argument("--arms", default=DEFAULT_ARMS)
    p.add_argument("--at-once", type=int, default=2, help="patterns that run at the same time")
    p.add_argument("--out", default="bench-memory.json")
    a = p.parse_args()
    traffic, timings = (SLOW, UNSET) if a.default_timings else (PATTERNS, {})
    env, runs, overhead = environment(), [], []
    with Cluster():
        # 12 pods at a time use about 5.5 GiB at the worst moment.
        patterns, arms = (a.patterns or ",".join(traffic)).split(","), a.arms.split(",")
        batches = [[(arm, pat, rep) for pat in patterns[i:i + a.at_once] for arm in arms] for rep in range(a.reps) for i in range(0, len(patterns), a.at_once)]
        for i, batch in enumerate(batches):
            say(f"batch {i + 1}/{len(batches)}: {sorted({b[1] for b in batch})} repetition {batch[0][2] + 1}")
            done, cost = run_batch(batch, a.seconds, traffic, timings)
            runs += done
            overhead.append(cost)
            save(a.out, {"environment": env, "parameters": {"policy": {k: v for k, v in {**POLICY, **timings}.items() if v}, "max_mb": MAX_MB, "sidecar_mb": SIDECAR_MB, "patterns": traffic,
                                                            "seconds": a.seconds, "reps": a.reps}, "runs": runs, "operator": overhead})
    for pat, arm in itertools.product(patterns, arms):
        r = [x for x in runs if x["pattern"] == pat and x["arm"] == arm]
        say(f"{pat:10} {arm:15} reserved {spread([x['reserved_avg'] for x in r], '{:.0f}'):16} used {spread([x['used_avg'] for x in r], '{:.0f}'):16}"
            f" oom {sum(x['oom_kills'] for x in r)} restarts {sum(x['restarts'] for x in r)} shrinks {sum(x['shrinks'] for x in r):.0f}")


if __name__ == "__main__":
    main()
