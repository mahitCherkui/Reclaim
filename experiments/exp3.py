#!/usr/bin/env python3
"""Experiment 3: can a fast resize loop lower *reserved* memory, and does it need the allocator?

A throwaway prototype controller, written to decide whether to build the real one.
Every arm serves the same traffic: two cycles of five 400 MiB bursts (4 s ramp, 1 s
hold, one every 6 s) followed by 60 s of quiet. 64 MiB stays live throughout.

  fixed          768 MiB request and limit, never resized
  usage-default  resizer driven by memory.current, default jemalloc
  usage-tuned    the same resizer, background_thread:true,dirty_decay_ms:1000
  aware-default  resizer driven by live memory, purges before a shrink, default jemalloc
  aware-request  the same, but only the request moves; the limit stays at 768 MiB

Version 2. Version 1 (results/history/exp3-v1.md) had no cooldown after growing and shrank
pods again in the middle of a burst. The rules below are unchanged.

All resizers share the same timing, headroom and growth rule. Reserved memory is what
the scheduler counts: the largest of the requested, allocated and applied values, so a
stuck shrink still counts as reserved.

Rules, fixed before the first full run ("clearly" as in report_phase1.py: medians at
least 20% apart, runs do not overlap):
  R1  aware-default reserves clearly less than fixed, with no OOM kills or restarts
  R2  aware-default reserves clearly less than usage-default
  R3  aware-default reserves clearly less than usage-tuned
R1 and R2 decide whether to build. R3 decides what may be claimed: if it fails, tuned
jemalloc plus a plain fast resizer is as good, and the documentation must say so.
"""
import concurrent.futures as cf
import subprocess
import threading
import time
import traceback

from common import CONTEXT, MIB, RESULTS, environment, http, kubectl, med, save, spread

ARMS = {
    "fixed": ("", None, True),
    "usage-default": ("", "usage", True),
    "usage-tuned": ("background_thread:true,dirty_decay_ms:1000", "usage", True),
    "aware-default": ("", "aware", True),
    "aware-request": ("", "aware", False),
}
LIVE_MB, BURST_MB, MAX_MB, MIN_MB = 64, 400, 768, 192
CYCLES, BURSTS, BURST_EVERY_S, QUIET_S = 2, 5, 6, 60
POLL_S, WINDOW_S, HEADROOM, GROW_AT = 0.5, 15, 1.2, 0.7
COOLDOWN_S, REPS, BATCH = 15, 4, 10
IMAGE, PORT = "reclaim/burstd:dev", 18903
PODS = f"http://127.0.0.1:{PORT}/api/v1/namespaces/default/pods"


def mib(quantity):
    units = {"Ki": 1 / 1024, "Mi": 1, "Gi": 1024}
    return float(quantity[:-2]) * units[quantity[-2:]] if quantity[-2:] in units else float(quantity) / MIB


def resources(mb, limit_follows=True):
    return {"requests": {"memory": f"{mb}Mi"},
            "limits": {"memory": f"{mb if limit_follows else MAX_MB}Mi"}}


def traffic(base, stop, errors):
    for _ in range(CYCLES):
        for _ in range(BURSTS):
            t0 = time.monotonic()
            try:
                status, _ = http("POST", f"{base}/burst?mb={BURST_MB}&ramp_ms=4000&hold_ms=1000")
                if status != 200:
                    errors.append(status)
            except OSError as e:
                errors.append(repr(e))
            time.sleep(max(0, BURST_EVERY_S - (time.monotonic() - t0)))
        time.sleep(QUIET_S)
    stop.set()


def run(arm, rep):
    malloc_conf, mode, limit_follows = ARMS[arm]
    name = f"exp3-{arm}-{rep}"
    url, base = f"{PODS}/{name}", f"{PODS}/{name}:8080/proxy"
    kubectl("delete", "pod", name, "--ignore-not-found", "--wait")
    status, body = http("POST", PODS, {
        "apiVersion": "v1", "kind": "Pod", "metadata": {"name": name},
        "spec": {"terminationGracePeriodSeconds": 0, "containers": [{
            "name": "burstd", "image": IMAGE, "imagePullPolicy": "Never",
            "env": [{"name": "BURSTD_LIVE_MB", "value": str(LIVE_MB)},
                    {"name": "MALLOC_CONF", "value": malloc_conf}],
            "resizePolicy": [{"resourceName": "memory", "restartPolicy": "NotRequired"}],
            "resources": resources(MAX_MB)}]}})
    assert status == 201, body
    try:
        while True:
            try:
                if http("GET", base + "/healthz", timeout=2)[0] == 200:
                    break
            except OSError:
                pass
            time.sleep(0.2)
        stop, errors = threading.Event(), []
        threading.Thread(target=traffic, args=(base, stop, errors), daemon=True).start()
        want, history, series, resizes = MAX_MB, [], [], 0
        start = last = grown = time.monotonic()
        while not stop.is_set():
            time.sleep(POLL_S)
            now = time.monotonic()
            status, s = http("GET", base + "/stats")
            pod = http("GET", url)[1]
            cs = pod["status"]["containerStatuses"][0]
            reserved = max(mib(x["memory"]) for x in (
                pod["spec"]["containers"][0]["resources"]["requests"],
                cs.get("allocatedResources") or {"memory": "0Mi"},
                (cs.get("resources") or {}).get("requests") or {"memory": "0Mi"}))
            if status != 200:
                errors.append(status)
                continue
            current = s["cgroup_current"] / MIB
            series.append(dict(t=round(now - start, 2), dt=round(now - last, 3), reserved=reserved,
                               current=round(current, 1), restarts=cs["restartCount"], oom=s["oom_kill"]))
            last = now
            if mode is None:
                continue
            reclaimable = (s["dirty"] + s["muzzy"]) / MIB if mode == "aware" else 0
            needed = max(0, current - s["inactive_file"] / MIB - reclaimable)
            history = [(t, v) for t, v in history if now - t <= WINDOW_S] + [(now, needed)]
            target = want
            if needed > GROW_AT * want:
                target = MAX_MB
                grown = now  # Still busy: restart the cooldown.
            elif now - start > WINDOW_S and now - grown > COOLDOWN_S:
                ideal = min(MAX_MB, max(MIN_MB, int(max(v for _, v in history) * HEADROOM)))
                if ideal < 0.9 * want:
                    target = ideal
            if target != want:
                if target < want and mode == "aware":
                    http("POST", base + "/purge")
                status, body = http("PATCH", url + "/resize", {"spec": {"containers": [
                    {"name": "burstd", "resources": resources(target, limit_follows)}]}},
                    "application/strategic-merge-patch+json")
                if status == 200:
                    grown = now if target > want else grown
                    want, resizes = target, resizes + 1
        total = sum(x["dt"] for x in series)
        return dict(arm=arm, rep=rep, resizes=resizes, errors=errors, series=series,
                    reserved_avg=sum(x["reserved"] * x["dt"] for x in series) / total,
                    used_avg=sum(x["current"] * x["dt"] for x in series) / total,
                    restarts=series[-1]["restarts"], oom=max(x["oom"] for x in series))
    except Exception:
        traceback.print_exc()
        raise
    finally:
        kubectl("delete", "pod", name, "--wait=false", check=False)


def clearly_less(a, b):
    return med(a) <= 0.8 * med(b) and max(a) < min(b)


def main():
    env = environment()
    proxy = subprocess.Popen(["kubectl", "--context", CONTEXT, "proxy", f"--port={PORT}"],
                             stdout=subprocess.DEVNULL)
    try:
        time.sleep(1)
        with cf.ThreadPoolExecutor(BATCH) as pool:
            runs = [j.result() for j in [pool.submit(run, a, r) for r in range(REPS) for a in ARMS]]
    finally:
        proxy.terminate()
    save("exp3.json", {"environment": env, "runs": runs, "parameters": {
        k: globals()[k] for k in ("LIVE_MB", "BURST_MB", "MAX_MB", "MIN_MB", "CYCLES", "BURSTS", "BURST_EVERY_S",
                                  "QUIET_S", "POLL_S", "COOLDOWN_S", "WINDOW_S", "HEADROOM", "GROW_AT", "REPS", "BATCH")}})
    r = {a: [x for x in runs if x["arm"] == a] for a in ARMS}
    reserved = {a: [x["reserved_avg"] for x in r[a]] for a in ARMS}
    bad = sum(x["restarts"] + x["oom"] for x in r["aware-default"])
    rules = [
        ("R1: aware-default clearly below fixed, no OOM kills or restarts",
         clearly_less(reserved["aware-default"], reserved["fixed"]) and bad == 0),
        ("R2: aware-default clearly below usage-default",
         clearly_less(reserved["aware-default"], reserved["usage-default"])),
        ("R3: aware-default clearly below usage-tuned",
         clearly_less(reserved["aware-default"], reserved["usage-tuned"])),
    ]
    out = ["# Experiment 3: lowering reserved memory\n",
           f"**Build decision: {'GO' if rules[0][1] and rules[1][1] else 'NO-GO'}.**\n",
           f"Prototype controller, {REPS} runs per arm, median [min-max]. Design and rules: `experiments/exp3.py`.\n",
           "| Arm | Reserved, MiB | Used, MiB | Resizes | OOM kills | Restarts | Failed requests |",
           "|---|---|---|---|---|---|---|"]
    for a in ARMS:
        out.append(f"| {a} | {spread(reserved[a], '{:.0f}')} | {spread([x['used_avg'] for x in r[a]], '{:.0f}')} | "
                   f"{spread([x['resizes'] for x in r[a]], '{:.0f}')} | {sum(x['oom'] for x in r[a])} | "
                   f"{sum(x['restarts'] for x in r[a])} | {sum(len(x['errors']) for x in r[a])} |")
    out += [""] + [f"- {text}: {'**passes**' if ok else '**fails**'}" for text, ok in rules]
    (RESULTS / "exp3.md").write_text("\n".join(out) + "\n")
    print("\n".join(out))


if __name__ == "__main__":
    main()
