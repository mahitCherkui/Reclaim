#!/usr/bin/env python3
"""Redis benchmark: the official image, unmodified. Reclaim attaches with LD_PRELOAD alone.

Every 40 s a client writes about 300 MiB of 5 KB values and then deletes them, with GETs and SETs of
small values in between. 1,000 marker keys in another database must survive to the end.
"""
import argparse
import concurrent.futures as cf

from lib import *  # noqa: F403

IMAGE = "redis:8.8.6"
ARMS = {"fixed": (None, ""), "fixed-tuned": (None, TUNED), "observe": ("Observe", ""), "enforce": ("Enforce", "")}
LOAD = r"""
R="redis-cli -h $H -p 8080"; B="redis-benchmark -h $H -p 8080 --csv"
until [ "$($R ping 2>/dev/null)" = PONG ]; do sleep 0.2; done
$R -n 1 eval 'for i=1,1000 do redis.call("SET","m"..i,i) end' 0 >/dev/null
$B -t set,get -n 5000 >/dev/null
END=$(($(date +%s)+SECONDS_TOTAL))
while [ $(date +%s) -lt $END ]; do
  T=$(date +%s)
  $B -t set -d 5000 -r 100000 -n 90000 -c 16 -P 8 | tail -1 | sed 's/^/burst,/'
  sleep 2; $R flushdb sync >/dev/null
  $B -t set,get -n 40000 -c 16 | tail -2 | sed 's/^/small,/'
  while [ $(($(date +%s)-T)) -lt 40 ]; do sleep 0.5; done
done
echo "markers,$($R -n 1 eval 'local n=0 for i=1,1000 do if redis.call("GET","m"..i)==tostring(i) then n=n+1 end end return n' 0)"
"""


def speed(rounds=8):
    """Throughput and latency of one server at a time. The main phase runs every server at once, so its speeds mostly show contention."""
    out, arms = [], list(ARMS)
    kubectl("-n", NS, "run", "speed", f"--image={IMAGE}", "--image-pull-policy=IfNotPresent", "--restart=Never", "--command", "--", "sleep", "3600")
    kubectl("-n", NS, "wait", "--for=condition=Ready", "pod/speed", "--timeout=60s")
    for r in range(rounds):
        for arm in arms[r % len(arms):] + arms[:r % len(arms)]:
            text = kubectl("-n", NS, "exec", "speed", "--", "redis-benchmark", "-h", f"{arm}-0", "-p", "8080", "--csv", "-t", "set,get", "-n", "300000", "-c", "16")
            for line in text.splitlines()[1:]:
                x = line.replace('"', "").split(",")
                out.append({"arm": arm, "round": r, "test": x[0], "rps": float(x[1]), "p50_ms": float(x[4]), "p99_ms": float(x[6])})
    return out


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--reps", type=int, default=3)
    p.add_argument("--seconds", type=int, default=240)
    p.add_argument("--out", default="bench-redis.json")
    a = p.parse_args()
    pull(f"docker.io/library/{IMAGE}")
    env, runs = environment(), []
    names = {f"{arm}-{rep}": arm for rep in range(a.reps) for arm in ARMS}
    with Cluster():
        for name, arm in names.items():
            mode, conf = ARMS[arm]
            objects = workload(name, mode is not None, image=IMAGE, container={
                "command": ["redis-server", "--port", "8080", "--save", "", "--appendonly", "no", "--protected-mode", "no", "--dir", "/tmp"]})
            if conf:  # Redis builds jemalloc with a prefix, which also renames the variable.
                objects[0]["spec"]["template"]["spec"]["containers"][0]["env"].append({"name": "JE_MALLOC_CONF", "value": conf})
            if mode:
                objects.append(policy(name, mode, window="8s", cooldown="5s"))
            apply(*objects)
        wait_ready()
        pods = {name: pod_of(name) for name in names}
        sampler = Sampler()
        sampler.start()
        before = operator_metrics()
        used, stop, t0 = {n: [] for n in names}, threading.Event(), time.monotonic()

        def watch(name):
            while not stop.is_set():
                out = kubectl("-n", NS, "exec", pods[name], "-c", "app", "--", "cat", "/sys/fs/cgroup/memory.current", check=False)
                if out:
                    used[name].append((time.monotonic() - t0, int(out) / MIB))
                stop.wait(1.5)

        with cf.ThreadPoolExecutor(len(names)) as pool:
            for name in names:
                pool.submit(watch, name)
            apply(*[{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": f"{n}-load"}, "spec": {"restartPolicy": "Never", "enableServiceLinks": False, "containers": [{
                "name": "load", "image": IMAGE, "imagePullPolicy": "IfNotPresent", "command": ["bash", "-c", LOAD],
                "env": [{"name": "H", "value": n}, {"name": "SECONDS_TOTAL", "value": str(a.seconds)}], "resources": {"requests": {"cpu": "50m", "memory": "32Mi"}}}]}} for n in names])
            for name in names:
                kubectl("-n", NS, "wait", "--for=jsonpath={.status.phase}=Succeeded", f"pod/{name}-load", f"--timeout={a.seconds + 120}s")
            stop.set()
        series, after = sampler.finish(), operator_metrics()
        alone = speed()
        for name, arm in names.items():
            lines = [x.replace('"', "").split(",") for x in kubectl("-n", NS, "logs", f"{name}-load").splitlines()]
            # redis-benchmark --csv: test, rps, avg, min, p50, p95, p99, max (ms)
            cost = cgroup(pods[name])
            runs.append(dict(arm=arm, name=name, reserved_avg=average(series[name]), used_avg=average(used[name]), used_peak=max(u[1] for u in used[name]),
                             markers=int(next(x[1] for x in lines if x[0] == "markers")), restarts=series[name][-1][2], oom_kills=cost["oom_kills"],
                             bursts=[{"rps": float(x[2]), "p99_ms": float(x[7])} for x in lines if x[0] == "burst"],
                             small=[{"test": x[1], "rps": float(x[2]), "p50_ms": float(x[5]), "p99_ms": float(x[7])} for x in lines if x[0] == "small"],
                             shrinks=total(after, "reclaim_resizes_total", policy=name, direction="shrink", result="applied")
                             - total(before, "reclaim_resizes_total", policy=name, direction="shrink", result="applied"), cpu_s=cost["cpu_s"],
                             used=[(round(x), round(y)) for x, y in used[name]]))
    save(a.out, {"environment": env, "parameters": {"image": IMAGE, "seconds": a.seconds, "reps": a.reps}, "runs": runs, "speed": alone})
    for arm in ARMS:
        r = [x for x in runs if x["arm"] == arm]
        say(f"{arm:12} reserved {spread([x['reserved_avg'] for x in r], '{:.0f}')} used {spread([x['used_avg'] for x in r], '{:.0f}')} small p99 "
            f"{spread([med([y['p99_ms'] for y in x['small']]) for x in r], '{:.2f}')} ms rps {spread([med([y['rps'] for y in x['small']]) for x in r], '{:.0f}')} "
            f"shrinks {sum(x['shrinks'] for x in r):.0f} restarts {sum(x['restarts'] for x in r)} markers {min(x['markers'] for x in r)}")


if __name__ == "__main__":
    main()
