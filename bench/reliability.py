#!/usr/bin/env python3
"""Reliability benchmark: many shrink and grow cycles on the same pods.

24 pods use limitPolicy Fixed with instant bursts. 4 pods use Follow with bursts that build up
over 3 s, the case Follow is meant for. Timings are short on purpose, to pack in cycles.
"""
import argparse

from lib import *  # noqa: F403

GROUPS = {"fixed": (24, "Fixed", ["-ramp-ms=0"]), "follow": (4, "Follow", ["-ramp-ms=3000"])}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--seconds", type=int, default=900)
    p.add_argument("--out", default="bench-reliability.json")
    a = p.parse_args()
    env, out = environment(), {}
    names = [(g, f"{g}-{i}") for g, (n, *_) in GROUPS.items() for i in range(n)]
    with Cluster():
        apply(*[o for g, name in names for o in workload(name, True, live_mb=32, max_mb=320, labels={"group": g})])
        wait_ready()
        apply(*[policy(g, "Enforce", {"group": g}, limitPolicy=limit, minMemory="64Mi", maxMemory="320Mi", window="3s", cooldown="5s",
                       maxConcurrentShrinks=n) for g, (n, limit, _) in GROUPS.items()])
        sampler = Sampler()
        sampler.start()
        before = operator_metrics()
        apply(*[loadgen(name, ["-pattern=sparse", "-every=18s", "-burst-mb=200", "-hold-ms=500", "-rate=5", "-sample=0", f"-duration={a.seconds}s",
                               *GROUPS[g][2]]) for g, name in names])
        loads = {name: load_result(name, a.seconds + 60) for _, name in names}
        time.sleep(10)  # Let the last cycle finish.
        after = operator_metrics()
        series = sampler.finish()
        grown = lambda name, **l: total(after, name, **l) - total(before, name, **l)
        for g in GROUPS:
            mine = [name for x, name in names if x == g]
            results = {}
            for (n, l), v in after.items():
                d = dict(l)
                v -= before.get((n, l), 0)  # The operator may have counted for an earlier run.
                if n == "reclaim_resizes_total" and d["policy"] == g and v:
                    results[f"{d['direction']}:{d['result']}"] = v
            q = lambda metric, x, **l: quantile(before, after, metric, x, policy=g, **l)
            out[g] = dict(pods=len(mine), resizes=results, purged_gib=grown("reclaim_freed_bytes_total", policy=g) / 2**30,
                          requests=sum(loads[n]["work"]["count"] + loads[n]["burst"]["count"] for n in mine),
                          failed_requests=sum(sum(loads[n]["errors"].values()) for n in mine),
                          restarts=sum(series[n][-1][2] for n in mine), oom_kills=sum(len(sampler.oom.get(n, ())) for n in mine),
                          pods_replaced=sum(len({x[3] for x in series[n]}) - 1 for n in mine),
                          reserved_avg=med([average(series[n]) for n in mine]),
                          shrink_s={str(x): q("reclaim_resize_duration_seconds", x, direction="shrink") for x in (.5, .99)},
                          purge_s={str(x): q("reclaim_purge_duration_seconds", x) for x in (.5, .99)},
                          grow_patch_s={str(x): q("reclaim_grow_patch_seconds", x) for x in (.5, .99)})
            say(f"{g}: {out[g]}")
        cost = operator_overhead(before, after, a.seconds + 10)
    save(a.out, {"environment": env, "parameters": {"seconds": a.seconds, "every_s": 18}, "groups": out, "operator": cost})


if __name__ == "__main__":
    main()
