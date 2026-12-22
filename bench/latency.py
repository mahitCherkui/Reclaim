#!/usr/bin/env python3
"""Latency benchmark: what Reclaim costs a busy service.

Every arm serves 1,000 open-loop requests a second (each allocates and hashes about 1 MiB) while
a 300 MiB burst comes and goes every 20 s, so `enforce` purges and resizes under load. The
arms run side by side, one pod each, and each repetition compares them with `fixed` from the same moment.
"""
import argparse

from lib import *  # noqa: F403
from memory import ARMS as ALL

ARMS = {k: ALL[k] for k in ("fixed", "fixed-tuned", "observe", "enforce")}
FAST = {"window": "6s", "cooldown": "3s"}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--reps", type=int, default=6)
    p.add_argument("--seconds", type=int, default=60)
    p.add_argument("--rate", type=int, default=1000)
    p.add_argument("--out", default="bench-latency.json")
    a = p.parse_args()
    env, runs = environment(), []
    with Cluster():
        for rep in range(a.reps):
            for arm, (mode, conf) in ARMS.items():
                objects = workload(arm, mode is not None, conf)
                if mode:
                    objects.append(policy(arm, mode, **FAST))
                apply(*objects)
            wait_ready()
            for arm in ARMS:  # Warm up through a separate pod, so its requests are not counted.
                warm = loadgen(arm, ["-rate=200", "-duration=5s", "-sample=0", "-pattern=steady"])
                warm["metadata"]["name"] = f"warm-{arm}-load"
                apply(warm)
            for arm in ARMS:
                load_result(f"warm-{arm}", 60)
            before_op, pods = operator_metrics(), {arm: pod_of(arm) for arm in ARMS}
            containers = {arm: ["app"] + (["reclaim-agent"] if ARMS[arm][0] else []) for arm in ARMS}
            before = {arm: {c: cgroup(pods[arm], c) for c in containers[arm]} for arm in ARMS}
            apply(*[loadgen(arm, ["-pattern=sparse", "-every=20s", "-burst-mb=300", "-hold-ms=1000", f"-rate={a.rate}", "-sample=0",
                                  f"-duration={a.seconds}s"]) for arm in ARMS])
            for arm in ARMS:
                load = load_result(arm, a.seconds + 60)
                cost = {c: {k: v - before[arm][c][k] for k, v in cgroup(pods[arm], c).items()} for c in containers[arm]}
                now = operator_metrics()
                runs.append(dict(arm=arm, rep=rep, work=load["work"], burst=load["burst"], errors=load["errors"],
                                 rps=load["work"]["count"] / a.seconds, app=cost["app"], sidecar=cost.get("reclaim-agent"),
                                 shrinks=total(now, "reclaim_resizes_total", policy=arm, direction="shrink", result="applied")
                                 - total(before_op, "reclaim_resizes_total", policy=arm, direction="shrink", result="applied"),
                                 sidecar_mem=float(kubectl("-n", NS, "exec", pods[arm], "-c", "reclaim-agent", "--", "cat", "/sys/fs/cgroup/memory.current")) / MIB
                                 if ARMS[arm][0] else None))
                w = load["work"]
                say(f"rep {rep + 1} {arm:12} p50 {w['p50_us']} p99 {w['p99_us']} p99.9 {w['p999_us']} us  cpu {cost['app']['cpu_s']:.1f}+"
                    f"{(cost.get('reclaim-agent') or {'cpu_s': 0})['cpu_s']:.2f}s errors {load['errors']}")
            save(a.out, {"environment": env, "parameters": {"rate": a.rate, "seconds": a.seconds, "reps": a.reps, "policy": {**POLICY, **FAST}}, "runs": runs,
                         "operator": operator_overhead(before_op, operator_metrics(), a.seconds)})
            kubectl("-n", NS, "delete", "reclaimpolicies", "--all", "--timeout=60s")
            kubectl("-n", NS, "delete", "deploy,svc,pod", "--all", "--wait", "--timeout=90s")


if __name__ == "__main__":
    main()
