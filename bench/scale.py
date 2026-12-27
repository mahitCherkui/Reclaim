#!/usr/bin/env python3
"""Scale benchmark: one policy, more and more pods, all bursting at once every 20 s.

Pods are small (64 MiB) because the node is. The limit here is the test machine, so the
result is a lower bound on what the operator can manage.
"""
import argparse
import concurrent.futures as cf

from lib import *  # noqa: F403

EVERY_S = 20


def burst(pod):
    t0 = time.monotonic()
    try:
        ok = http("POST", f"{PODS}/{pod}:8080/proxy/burst?mb=36&hold_ms=500&ramp_ms=500")[0] == 200
    except OSError:
        ok = False
    return ok, time.monotonic() - t0


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--pods", default="25,50,100,130")
    p.add_argument("--seconds", type=int, default=90)
    p.add_argument("--out", default="bench-scale.json")
    a = p.parse_args()
    env, steps = environment(), []
    small = {"resources": resources(64, cpu="10m"), "readinessProbe": {"tcpSocket": {"port": 8080}, "periodSeconds": 5}}
    objects = workload("many", True, live_mb=4, max_mb=64, container=small)
    side = objects[0]["spec"]["template"]["spec"]["initContainers"]
    for c in side:
        c["resources"] = resources(16, cpu="5m")
    with Cluster():
        for n in map(int, a.pods.split(",")):
            objects[0]["spec"]["replicas"] = n
            apply(*objects)
            kubectl("-n", NS, "rollout", "status", "deploy/many", "--timeout=240s")
            apply(policy("many", "Enforce", minMemory="16Mi", maxMemory="64Mi", window="4s", cooldown="5s", maxConcurrentShrinks=50))
            time.sleep(15)
            pods = kubectl("-n", NS, "get", "pods", "-l", "app=many", "-o", "jsonpath={.items[*].metadata.name}").split()
            before, results, start = operator_metrics(), [], time.monotonic()
            with cf.ThreadPoolExecutor(n) as pool:
                while time.monotonic() - start < a.seconds:
                    t0 = time.monotonic()
                    results += pool.map(burst, pods)
                    time.sleep(max(0, EVERY_S - (time.monotonic() - t0)))
            seconds, after = time.monotonic() - start, operator_metrics()
            grown = lambda name, **l: total(after, name, **l) - total(before, name, **l)
            q = lambda metric, x, **l: quantile(before, after, metric, x, **l)
            status = json.loads(kubectl("-n", NS, "get", "pods", "-l", "app=many", "-o", "json"))["items"]
            # As in the endurance report: a shrink that the operator called off is not a failed resize.
            stopped = sum(grown("reclaim_resizes_total", direction="shrink", result=r) for r in ("UsageAboveTarget", "PurgeFailed", "AgentUnreachable"))
            step = dict(pods=n, managed=total(after, "reclaim_agent_up", policy="many"), seconds=seconds, bursts=len(results), failed_bursts=sum(not r[0] for r in results),
                        shrinks=grown("reclaim_resizes_total", direction="shrink", result="applied"), grows=grown("reclaim_resizes_total", direction="grow", result="applied"),
                        stopped_before_resizing=stopped,
                        failed_resizes=sum(v - before.get(k, 0) for k, v in after.items() if k[0] == "reclaim_resizes_total" and ("result", "applied") not in k[1]) - stopped,
                        reconciles_per_s=grown("controller_runtime_reconcile_total", controller="reclaimpolicy") / seconds,
                        reconcile_s={str(x): q("controller_runtime_reconcile_time_seconds", x, controller="reclaimpolicy") for x in (.5, .99)},
                        grow_patch_s={str(x): q("reclaim_grow_patch_seconds", x) for x in (.5, .99)},
                        restarts=sum(c["restartCount"] for x in status for c in x["status"]["containerStatuses"]), **operator_overhead(before, after, seconds))
            step["resizes_per_min"] = (step["shrinks"] + step["grows"]) * 60 / seconds
            say(step)
            steps.append(step)
            save(a.out, {"environment": env, "parameters": {"every_s": EVERY_S, "burst_mb": 36, "max_mb": 64}, "steps": steps})


if __name__ == "__main__":
    main()
