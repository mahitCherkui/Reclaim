#!/usr/bin/env python3
"""Does the operator name the right reason for growing memory?

Real containers grow for a known reason while the operator only observes them. Every kind of growth
runs with several rates, sizes and noise. The verdict at the end is compared with the truth.
"""
import argparse
import concurrent.futures as cf
import random

from lib import *  # noqa: F403

CLEAR = {"leak": "PossibleLeak", "leak-with-bursts": "PossibleLeak", "warm-up": "WorkingSet", "steady": "Steady", "bursts": "Steady",
         "growing-bursts": "Spikes", "fragments": "Fragmentation"}


def drive(kind, variant, name, seconds):
    """Sends requests that make the service grow in one way."""
    rng, ip, start = random.Random(f"{kind}{variant}"), None, time.monotonic()
    ip = json.loads(kubectl("-n", NS, "get", "pod", pod_of(name), "-o", "json"))["status"]["podIP"]
    speed = (0.6, 1.0, 1.6)[variant % 3]

    def post(path):
        sh("docker", "exec", "reclaim-control-plane", "curl", "-sf", "-m", "20", "-X", "POST", f"http://{ip}:8080/{path}")

    while (at := time.monotonic() - start) < seconds:
        done = at / seconds
        if kind.startswith("leak"):
            post(f"live?mb={int(64 + 250 * speed * done)}")
        elif kind == "warm-up":  # Fills a cache for two fifths of the time.
            post(f"live?mb={int(64 + 250 * speed * min(1, done / 0.4))}")
        elif kind == "fragments":
            post(f"fragment?mb={int(300 * speed * done)}")
        if kind in ("bursts", "leak-with-bursts") and rng.random() < 0.4:
            post(f"burst?mb={rng.randint(50, 200)}&hold_ms=300")
        if kind == "growing-bursts":
            post(f"burst?mb={int(30 + 300 * speed * done)}&hold_ms=300")
        time.sleep(rng.uniform(1.0, 3.0))


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--variants", type=int, default=3)
    p.add_argument("--seconds", type=int, default=900)
    p.add_argument("--out", default="bench-diagnose.json")
    a = p.parse_args()
    env, runs = environment(), []
    with Cluster():
        cases = [(k, v, f"{k}-{v}") for k in CLEAR for v in range(a.variants)]
        for _, _, name in cases:
            # Nothing is resized here, and together they would ask for more than the node has.
            apply(*workload(name, True, container={"resources": resources(256, MAX_MB)}), policy(name, "Observe"))
        for _, _, name in cases:  # wait_ready would overlook pods that do not exist yet.
            kubectl("-n", NS, "rollout", "status", f"deploy/{name}", "--timeout=120s")
        with cf.ThreadPoolExecutor(len(cases)) as pool:
            jobs = [pool.submit(drive, k, v, n, a.seconds) for k, v, n in cases]
            [j.result() for j in jobs]
        time.sleep(12)  # The status is written every ten seconds.
        for kind, variant, name in cases:
            s = json.loads(kubectl("-n", NS, "get", "reclaimpolicy", name, "-o", "json"))["status"]["pods"][0]
            runs.append(dict(kind=kind, variant=variant, truth=CLEAR[kind], verdict=s.get("growthCause", ""), confidence=s.get("growthConfidencePercent", 0),
                             mib_per_hour=round(mib(s.get("growthPerHour")), 1)))
            say(runs[-1])
    leaks = [r for r in runs if r["truth"] == "PossibleLeak"]
    others = [r for r in runs if r["truth"] != "PossibleLeak"]
    summary = dict(right=sum(r["truth"] == r["verdict"] for r in runs), of=len(runs), leaks_found=sum(r["verdict"] == "PossibleLeak" for r in leaks), leaks=len(leaks),
                   false_leaks=sum(r["verdict"] == "PossibleLeak" for r in others), others=len(others))
    save(a.out, {"environment": env, "parameters": {"seconds": a.seconds, "variants": a.variants}, "summary": summary, "runs": runs})
    print(summary)


if __name__ == "__main__":
    main()
