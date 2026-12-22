#!/usr/bin/env python3
"""Experiment 1: does purging before a shrink change what happens?

Burst, free, then lower the limit above live memory but below held memory.
  A  docker update, no purge     B  docker update after a purge
  C  Kubernetes resize, no purge D  Kubernetes resize after a purge
Every run uses a fresh container or pod. A Kubernetes resize that is not applied
within STUCK_S is "stuck"; that is longer than the kubelet's 60 s sync period,
so at least one retry has happened.
"""
import argparse
import concurrent.futures as cf
import subprocess
import time

from common import CONTEXT, MIB, environment, http, kubectl, save, sh

LIVE_MB, BURST_MB, START_MB, TARGET_MB = 64, 400, 768, 256
STUCK_S = 75
IMAGE = "reclaim/burstd:dev"
PROXY = "http://127.0.0.1:18901"


def prepare(base, purge):
    """Waits for the server, runs the burst, optionally purges. Returns stats before and after."""
    for _ in range(600):
        try:
            if http("GET", base + "/healthz", timeout=2)[0] == 200:
                break
        except OSError:
            pass
        time.sleep(0.1)
    else:
        raise RuntimeError("burstd did not become ready")
    status, body = http("POST", f"{base}/burst?mb={BURST_MB}&hold_ms=200")
    assert status == 200, body
    held = http("GET", base + "/stats")[1]
    if purge:
        assert http("POST", base + "/purge")[0] == 200
    return held, http("GET", base + "/stats")[1]


def run_docker(case, i):
    name = f"exp1-{case.lower()}-{i}"
    sh("docker", "rm", "-f", name, check=False)
    sh("docker", "run", "-d", "--name", name, "-p", "127.0.0.1::8080",
       "-m", f"{START_MB}m", "--memory-swap", f"{START_MB}m",
       "-e", f"BURSTD_LIVE_MB={LIVE_MB}", IMAGE)
    try:
        port = sh("docker", "port", name, "8080").rsplit(":", 1)[1]
        base = f"http://127.0.0.1:{port}"
        held, before = prepare(base, purge=case == "B")
        t0 = time.monotonic()
        p = subprocess.run(["docker", "update", "-m", f"{TARGET_MB}m", "--memory-swap",
                            f"{TARGET_MB}m", name], capture_output=True, text=True)
        elapsed = time.monotonic() - t0
        time.sleep(1)  # An OOM kill is asynchronous.
        state = sh("docker", "inspect", "-f", "{{.State.Running}} {{.State.OOMKilled}}", name)
        after = None
        if state.startswith("true"):
            after = http("GET", base + "/stats")[1]
            applied = after["cgroup_max"] == TARGET_MB * MIB
            outcome = "applied" if applied and after["oom_kill"] == 0 else "rejected"
        else:
            outcome = "killed"
        return dict(case=case, run=i, outcome=outcome, seconds=round(elapsed, 3), held=held,
                    before=before, after=after, state=state, error=p.stderr.strip(), restarts=None)
    finally:
        sh("docker", "rm", "-f", name, check=False)


def run_kube(case, i):
    name = f"exp1-{case.lower()}-{i}"
    pod_url = f"{PROXY}/api/v1/namespaces/default/pods/{name}"
    kubectl("delete", "pod", name, "--ignore-not-found", "--wait")
    memory = lambda mb: {"requests": {"memory": f"{mb}Mi"}, "limits": {"memory": f"{mb}Mi"}}
    pod = {
        "apiVersion": "v1", "kind": "Pod",
        "metadata": {"name": name, "labels": {"exp": "exp1"}},
        "spec": {
            "terminationGracePeriodSeconds": 0,
            "containers": [{
                "name": "burstd", "image": IMAGE, "imagePullPolicy": "Never",
                "env": [{"name": "BURSTD_LIVE_MB", "value": str(LIVE_MB)}],
                "resizePolicy": [{"resourceName": "memory", "restartPolicy": "NotRequired"}],
                "resources": memory(START_MB),
            }],
        },
    }
    status, body = http("POST", f"{PROXY}/api/v1/namespaces/default/pods", pod)
    assert status == 201, body
    base = f"{pod_url}:8080/proxy"
    try:
        held, before = prepare(base, purge=case == "D")
        patch = {"spec": {"containers": [{"name": "burstd", "resources": memory(TARGET_MB)}]}}
        t0 = time.monotonic()
        status, body = http("PATCH", pod_url + "/resize", patch,
                            "application/strategic-merge-patch+json")
        assert status == 200, body
        outcome, conditions = "stuck", []
        while time.monotonic() - t0 < STUCK_S:
            pod_now = http("GET", pod_url)[1]
            cs = pod_now["status"]["containerStatuses"][0]
            conditions = [c for c in pod_now["status"]["conditions"] if c["type"].startswith("PodResize")]
            if cs["restartCount"] > 0 or not cs["state"].get("running"):
                outcome = "killed"
                break
            if cs.get("resources", {}).get("limits", {}).get("memory") == f"{TARGET_MB}Mi":
                outcome = "applied"
                break
            time.sleep(0.1)
        elapsed = time.monotonic() - t0
        after = None if outcome == "killed" else http("GET", base + "/stats")[1]
        if outcome == "applied" and after["cgroup_max"] != TARGET_MB * MIB:
            outcome = "status-only"  # The API says done but the cgroup disagrees.
        return dict(case=case, run=i, outcome=outcome, seconds=round(elapsed, 3), held=held,
                    before=before, after=after, restarts=cs["restartCount"],
                    conditions=[{k: c.get(k) for k in ("type", "reason", "message")} for c in conditions])
    finally:
        kubectl("delete", "pod", name, "--wait=false", check=False)


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--runs", type=int, default=20)
    ap.add_argument("--parallel", type=int, default=10, help="pods at once")
    args = ap.parse_args()
    env = environment()
    proxy = subprocess.Popen(["kubectl", "--context", CONTEXT, "proxy", "--port=18901"],
                             stdout=subprocess.DEVNULL)
    try:
        time.sleep(1)
        with cf.ThreadPoolExecutor(2) as dock, cf.ThreadPoolExecutor(args.parallel) as kube:
            # Alternate cases so slow drift in the machine affects them equally.
            jobs = [dock.submit(run_docker, c, i) for i in range(args.runs) for c in "AB"]
            jobs += [kube.submit(run_kube, c, i) for i in range(args.runs) for c in "CD"]
            runs = [j.result() for j in jobs]
    finally:
        proxy.terminate()
    for case in "ABCD":
        outcomes = [r["outcome"] for r in runs if r["case"] == case]
        print(case, {o: outcomes.count(o) for o in sorted(set(outcomes))})
    save("exp1.json", {
        "environment": env,
        "parameters": dict(live_mb=LIVE_MB, burst_mb=BURST_MB, start_mb=START_MB,
                           target_mb=TARGET_MB, stuck_s=STUCK_S, runs=args.runs,
                           parallel_pods=args.parallel),
        "runs": runs,
    })


if __name__ == "__main__":
    main()
