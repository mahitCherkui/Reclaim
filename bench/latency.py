#!/usr/bin/env python3
"""Latency benchmark: what Reclaim costs a busy service.

Every arm serves 1,000 open-loop requests a second (each allocates and hashes about 1 MiB) while
a 300 MiB burst comes and goes every 20 s, so `enforce` purges and resizes under load. The
arms run side by side, one pod each, and each repetition compares them with `fixed` from the same moment.

The same work can take a different amount of CPU time from one pod to the next: cores differ, and
so do their neighbors. `control` is a second, identical `fixed`, which shows how large that error
is. The arms take turns going first, and a repetition is done again if other programs were busy.

The shortened timings make Reclaim shrink far more often than its defaults would. With
--default-timings the policy uses the defaults of the CRD, and a burst comes every 10 minutes. Let that run last over
10 minutes, or it ends before a burst has to fault in what a shrink gave back.

--budget compares policies with and without cpuBudgetPercent, and also records reserved memory:
the budget trades one for the other.
"""
import argparse

from lib import *  # noqa: F403
from memory import ARMS as ALL

ARMS = {"fixed": ALL["fixed"], "control": ALL["fixed"], **{k: ALL[k] for k in ("fixed-tuned", "observe", "enforce")}}
BUDGETS = {"fixed": ALL["fixed"], "control": ALL["fixed"], "enforce": ALL["enforce"], "budget-2": ALL["enforce"], "budget-1": ALL["enforce"]}
FAST = {"window": "6s", "cooldown": "5s"}
DEFAULTS = {"window": "5m", "cooldown": "2m", "resizeTimeout": "60s", "agentTimeout": "30s"}  # as in operator/api/v1alpha1/types.go
MAX_OUTSIDE_CORES = 4


def wait_until_quiet(minutes=60):
    end = time.time() + minutes * 60
    while (outside_cores() or 0) > MAX_OUTSIDE_CORES:
        if time.time() > end:
            raise RuntimeError(f"other programs have used more than {MAX_OUTSIDE_CORES} cores for {minutes} minutes")
        time.sleep(10)


def repetition(rep, order, a):
    for arm in order:
        mode, conf = a.arms[arm]
        extra = {"cpuBudgetPercent": int(arm[7:])} if arm.startswith("budget-") else {}
        objects = workload(arm, mode is not None, conf)
        if mode:
            objects.append(policy(arm, mode, **a.timings, **extra))
        apply(*objects)
    wait_ready()
    for arm in order:  # Warm up through a separate pod, so its requests are not counted.
        warm = loadgen(arm, ["-rate=200", "-duration=5s", "-sample=0", "-pattern=steady"])
        warm["metadata"]["name"] = f"warm-{arm}-load"
        apply(warm)
    for arm in order:
        load_result(f"warm-{arm}", 60)
    before_op, pods = operator_metrics(), {arm: pod_of(arm) for arm in order}
    containers = {arm: ["app"] + (["reclaim-agent"] if a.arms[arm][0] else []) for arm in order}
    before = {arm: {c: cgroup(pods[arm], c) for c in containers[arm]} for arm in order}
    apply(*[loadgen(arm, ["-pattern=sparse", f"-every={a.every}s", "-burst-mb=300", "-hold-ms=1000", f"-rate={a.rate}", "-sample=0",
                          f"-duration={a.seconds}s"]) for arm in order])
    sampler = Sampler() if a.budget else None
    if sampler:
        sampler.start()
    outside = []
    for _ in range(a.seconds // 10):
        time.sleep(10)
        outside.append(outside_cores() or 0)
    series = sampler.finish() if sampler else {}
    runs = []
    for slot, arm in enumerate(order):
        load = load_result(arm, 60)
        cost = {c: {k: v - before[arm][c][k] for k, v in cgroup(pods[arm], c).items()} for c in containers[arm]}
        now = operator_metrics()
        runs.append(dict(arm=arm, rep=rep, slot=slot, work=load["work"], burst=load["burst"], errors=load["errors"],
                         rps=load["work"]["count"] / a.seconds, app=cost["app"], sidecar=cost.get("reclaim-agent"), outside_cores=med(outside),
                         shrinks=total(now, "reclaim_resizes_total", policy=arm, direction="shrink", result="applied")
                         - total(before_op, "reclaim_resizes_total", policy=arm, direction="shrink", result="applied"),
                         sidecar_mem=(before[arm]["reclaim-agent"]["memory"] + cost["reclaim-agent"]["memory"]) / MIB if a.arms[arm][0] else None))
        if sampler:
            runs[-1]["reserved_avg"] = average(series[arm])
        w = load["work"]
        say(f"rep {rep + 1} {arm:12} p50 {w['p50_us']} p99 {w['p99_us']} p99.9 {w['p999_us']} us  cpu {cost['app']['cpu_s']:.1f}+"
            f"{(cost.get('reclaim-agent') or {'cpu_s': 0})['cpu_s']:.3f}s, library {cost['app']['library_cpu_s']:.3f}s errors {load['errors']}")
    overhead = operator_overhead(before_op, operator_metrics(), a.seconds)
    kubectl("-n", NS, "delete", "reclaimpolicies", "--all", "--timeout=60s")
    kubectl("-n", NS, "delete", "deploy,svc,pod", "--all", "--wait", "--timeout=90s")
    return runs, overhead


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--reps", type=int, default=15)
    p.add_argument("--seconds", type=int, default=60)
    p.add_argument("--rate", type=int, default=1000)
    p.add_argument("--default-timings", action="store_true")
    p.add_argument("--budget", action="store_true")
    p.add_argument("--out", default="bench-latency.json")
    a = p.parse_args()
    a.timings, a.every = (DEFAULTS, 600) if a.default_timings else (FAST, 20)
    a.arms = BUDGETS if a.budget else ARMS
    env, runs, repeated, names = environment(), [], [], list(a.arms)
    with Cluster():
        rep = 0
        while rep < a.reps:
            wait_until_quiet()
            done, overhead = repetition(rep, names[rep % len(names):] + names[:rep % len(names)], a)
            if done[0]["outside_cores"] > MAX_OUTSIDE_CORES:
                say(f"rep {rep + 1} again: other programs used {done[0]['outside_cores']:.1f} cores")
                repeated += done
                continue
            runs += done
            rep += 1
            save(a.out, {"environment": env, "parameters": {"rate": a.rate, "seconds": a.seconds, "reps": a.reps, "every_s": a.every, "policy": {**POLICY, **a.timings},
                                                            "max_outside_cores": MAX_OUTSIDE_CORES}, "runs": runs, "repeated": repeated, "operator": overhead})


if __name__ == "__main__":
    main()
