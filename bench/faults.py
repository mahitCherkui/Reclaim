#!/usr/bin/env python3
"""Fault injection. Each scenario breaks one thing in a real cluster and records what happened.

A probe sends a small request to the service every 100 ms throughout. "Impact" is its failures and
longest gap. Recovery is the time from the end of the fault (or from the fault itself where it does not
end) until the expected state was seen. Faults that hit the whole cluster run one at a time.
"""
import argparse
import concurrent.futures as cf
import traceback

from lib import *  # noqa: F403

NODE = "reclaim-control-plane"
QUICK = {"window": "5s", "cooldown": "3s", "agentTimeout": "12s", "resizeTimeout": "10s"}


def node(script):
    return sh("docker", "exec", NODE, "sh", "-c", script)


class Case:
    """One service under one policy, shrunk and ready for its fault."""

    def __init__(self, name, limit="Fixed", ready="shrunk", malloc=True, **spec):
        self.name, self.gaps, self.failures, self.probes = name, [], 0, 0
        objects = workload(name, True)
        if not malloc:  # A server without jemalloc.
            app = objects[0]["spec"]["template"]["spec"]["containers"][0]
            app.update(image="reclaim/agentd:dev", command=["sh", "-c", "sleep 3600"])
            app.pop("readinessProbe")
        apply(*objects)
        kubectl("-n", NS, "rollout", "status", f"deploy/{name}", "--timeout=60s")
        self.pod = pod_of(name)
        self.uid = self.get()["metadata"]["uid"]
        self.stop = threading.Event()
        if malloc:
            threading.Thread(target=self.probe, daemon=True).start()
            self.burst(300, 200)
        apply(policy(name, "Enforce", **{**QUICK, "limitPolicy": limit, **spec}))
        if ready == "shrunk":
            self.until(lambda: self.applied()[0] < 200, 60)

    def probe(self):
        last = time.monotonic()
        while not self.stop.wait(0.1):
            self.probes += 1
            try:
                # Straight to the pod from the node, so an API server fault is not counted as an app fault.
                node(f"curl -sf -m 5 -o /dev/null http://{self.ip}:8080/work")
                now = time.monotonic()
                self.gaps.append(now - last)
                last = now
            except RuntimeError:
                self.failures += 1

    def get(self):
        pod = json.loads(kubectl("-n", NS, "get", "pod", self.pod, "-o", "json"))
        self.ip = pod["status"].get("podIP")
        return pod

    def applied(self):
        c = next(c for c in self.get()["status"]["containerStatuses"] if c["name"] == "app")
        r = c["resources"]
        return mib(r["requests"]["memory"]), mib(r["limits"]["memory"])

    def state(self):
        pods = json.loads(kubectl("-n", NS, "get", "reclaimpolicy", self.name, "-o", "json")).get("status", {}).get("pods", [])
        return pods[0] if pods else {}

    def burst(self, mb, hold_ms, ramp_ms=0):
        return node(f"curl -sf -m 60 -X POST 'http://{self.ip}:8080/burst?mb={mb}&hold_ms={hold_ms}&ramp_ms={ramp_ms}'")

    def burst_later(self, *args):
        threading.Thread(target=self.burst, args=args, daemon=True).start()

    def pid(self, comm):
        """Host PID of a process in this pod."""
        uid = self.uid.replace("-", "_")
        return node(f"for p in $(pgrep -f {comm}); do grep -q '{uid}' /proc/$p/cgroup 2>/dev/null && echo $p; done | head -1")

    def until(self, check, timeout=60):
        t0 = time.monotonic()
        while time.monotonic() - t0 < timeout:
            try:
                if check():
                    return round(time.monotonic() - t0, 1)
            except (RuntimeError, StopIteration, KeyError):
                pass
            time.sleep(0.25)
        raise AssertionError(f"not reached in {timeout} s; state {self.state()}, applied {self.applied()}")

    def holds(self, check, seconds):
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            assert check(), f"broke; state {self.state()}, applied {self.applied()}"
            time.sleep(0.5)

    def impact(self):
        self.stop.set()
        app = next(c for c in self.get()["status"]["containerStatuses"] if c["name"] == "app")
        return dict(probes=self.probes, failed=self.failures, longest_gap_s=round(max(self.gaps, default=0), 2), app_restarts=app["restartCount"])


def kill_operator():
    kubectl("-n", "reclaim-system", "delete", "pod", "-l", "app.kubernetes.io/name=reclaim", "--grace-period=0", "--force")


def small(c):
    return lambda: c.applied()[0] < 200


def full(c):
    return lambda: c.applied()[0] == 768


def operator_crash(c):
    c.burst(300, 200)
    c.until(lambda: c.state().get("phase") in ("Purging", "Verifying", "Resizing") or c.applied()[0] > 200, 20)
    kill_operator()
    return c.until(lambda: small(c)() and c.state().get("phase") in ("Stable", "Cooldown"), 90)


def sidecar_crash(c):
    node(f"kill -9 {c.pid('reclaim-agentd')}")
    c.until(lambda: any(s["restartCount"] for s in c.get()["status"]["initContainerStatuses"] if s["name"] == "reclaim-agent"), 30)
    c.burst_later(300, 4000)
    return c.until(lambda: c.applied()[0] > 300, 30)


def agent_frozen(c):
    pid = c.pid("reclaim-agentd")
    node(f"kill -STOP {pid}")
    took = c.until(full(c), 40)
    node(f"kill -CONT {pid}")
    c.until(small(c), 60)
    return took


def network_cut(c):
    node("iptables -I FORWARD -p tcp --dport 9443 -j DROP")
    try:
        c.until(full(c), 40)
    finally:
        node("iptables -D FORWARD -p tcp --dport 9443 -j DROP")
    return c.until(small(c), 60)


def slow_metrics(c):
    pid = c.pid("reclaim-agentd")
    stop = time.monotonic() + 25
    while time.monotonic() < stop:
        node(f"kill -STOP {pid}; sleep 3; kill -CONT {pid}; sleep 1")
        assert small(c)(), "gave memory back although the agent was only slow"
    return c.until(lambda: c.state().get("phase") in ("Stable", "Cooldown") and not c.state().get("message"), 30)


def api_server_frozen(c):
    """Longer than the operator's lease, so it must also give up leadership and restart."""
    node("kill -STOP $(pgrep -f ^kube-apiserver)")
    try:
        c.burst(300, 1000)
        assert node("curl -sk -m 3 https://localhost:6443/livez || echo down") == "down", "the fault had no effect"
        time.sleep(25)
    finally:
        node("kill -CONT $(pgrep -f ^kube-apiserver)")
    t0 = time.monotonic()
    # Recovered means it reacts again, not that the old status still reads well.
    c.burst_later(300, 40000)
    c.until(lambda: c.applied()[0] > 300, 60)
    took = round(time.monotonic() - t0, 1)
    c.until(small(c), 90)
    return took


def library_lost(c):
    # The library's socket disappears, so the agent can neither read the heap nor purge.
    before = c.applied()
    sock = node(f"ls /var/lib/kubelet/pods/{c.uid}/volumes/kubernetes.io~empty-dir/reclaim/*.sock")
    node(f"mv {sock} {sock}.gone")
    try:
        c.until(full(c), 40)
        assert before[0] < 200
    finally:
        node(f"mv {sock}.gone {sock}")
    return c.until(small(c), 90)


def node_full(c):
    free = int(kubectl("get", "node", NODE, "-o", "jsonpath={.status.allocatable.memory}").removesuffix("Ki")) // 1024
    used = 0
    for p in json.loads(kubectl("get", "pods", "-A", "-o", "json"))["items"]:
        if p["status"]["phase"] == "Running":
            used += sum(mib(x["resources"].get("requests", {}).get("memory", "0Mi")) for x in p["spec"]["containers"] + [
                i for i in p["spec"].get("initContainers", []) if i.get("restartPolicy") == "Always"])
    apply({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "filler"}, "spec": {"terminationGracePeriodSeconds": 0, "containers": [{
        "name": "x", "image": "reclaim/agentd:dev", "imagePullPolicy": "Never", "command": ["sleep", "3600"],
        "resources": {"requests": {"memory": f"{int(free - used - 60)}Mi"}}}]}})
    kubectl("-n", NS, "wait", "--for=condition=Ready", "pod/filler", "--timeout=30s")
    try:
        c.burst_later(400, 8000)
        c.until(lambda: c.state().get("growing") and c.state().get("reason") in ("ResizeDeferred", "ResizeInfeasible", "GrowthPending"), 20)
        c.until(lambda: json.loads(node(f"curl -s http://{c.ip}:8080/stats"))["cgroup_current"] > 400 * MIB, 10)
    finally:
        kubectl("-n", NS, "delete", "pod", "filler", "--wait")
    return c.until(small(c), 90)


def instant_spike(c):
    c.burst_later(600, 5000)
    return c.until(lambda: c.applied()[0] > 600, 20)


def no_jemalloc(c):
    c.until(lambda: c.state().get("message"), 30)
    c.holds(full(c), 15)
    return 0


def outside_resize(c):
    kubectl("-n", NS, "patch", "pod", c.pod, "--subresource=resize", "--patch",
            json.dumps({"spec": {"containers": [{"name": "app", "resources": {"requests": {"memory": "500Mi"}}}]}}))
    took = c.until(lambda: c.applied()[0] == 500, 10)
    c.until(small(c), 60)  # Reclaim takes over again after a normal cycle rather than fighting at once.
    return took


def page_cache(c):
    c.burst(300, 200)
    # 400 MiB of file pages, charged to the service. The kubelet refuses limits below raw usage.
    kubectl("-n", NS, "exec", c.pod, "-c", "app", "--", "dd", "if=/dev/zero", "of=/run/reclaim/big", "bs=1M", "count=400")
    c.until(lambda: c.state().get("phase") == "Backoff", 60)
    assert c.applied()[1] > 400, c.applied()
    kubectl("-n", NS, "exec", c.pod, "-c", "app", "--", "rm", "/run/reclaim/big")
    return c.until(lambda: c.applied()[1] < 250, 90)


def pod_deleted(c):
    c.burst(300, 200)
    old = c.pod
    c.stop.set()
    kubectl("-n", NS, "delete", "pod", old, "--wait=false")
    t0 = time.monotonic()
    while True:
        pods = [p for p in json.loads(kubectl("-n", NS, "get", "pods", "-l", f"app={c.name}", "-o", "json"))["items"] if not p["metadata"].get("deletionTimestamp")]
        if pods and pods[0]["status"]["phase"] == "Running":
            break
        assert time.monotonic() - t0 < 60
        time.sleep(0.3)
    c.pod = pods[0]["metadata"]["name"]
    return c.until(lambda: c.state().get("name") == c.pod and small(c)(), 60)


def policy_deleted_while_down(c):
    kubectl("-n", "reclaim-system", "scale", "deploy/reclaim-operator", "--replicas=0")
    kubectl("-n", NS, "delete", "reclaimpolicy", c.name, "--wait=false")
    time.sleep(5)
    assert small(c)()
    kubectl("-n", "reclaim-system", "scale", "deploy/reclaim-operator", "--replicas=1")
    return c.until(full(c), 60)


def invalid_policy(_):
    for change in ({"minMemory": "2Gi"}, {"headroomPercent": -5}, {"selector": {}}, {"mode": "Yolo"}):
        p = subprocess.run(["kubectl", "--context", CONTEXT, "-n", NS, "apply", "-f", "-"], capture_output=True, text=True,
                           input=json.dumps(policy("bad", change.pop("mode", "Enforce"), **change)))
        assert p.returncode != 0, change
    return 0


LOCAL = {  # Can run side by side.
    "sidecar crash": (sidecar_crash, {}, "restarts alone; the next burst still grows the pod"),
    "agent frozen": (agent_frozen, {}, "after agentTimeout the pod gets its original memory back"),
    "slow metrics": (slow_metrics, {}, "short silences change nothing"),
    "library unreachable": (library_lost, {}, "no blind shrink; original memory back; shrinks again once fixed"),
    "memory spike after a shrink": (instant_spike, {}, "no OOM kill (limit never moved); request grows"),
    "unsupported allocator": (no_jemalloc, {"malloc": False, "ready": "no"}, "never resized; status says why"),
    "resize by someone else": (outside_resize, {}, "accepted, no fight"),
    "page cache above the target": (page_cache, {"limit": "Follow", "ready": "no"}, "the shrink is refused, retried with backoff, and works once the cache is gone"),
    "pod deleted mid-cycle": (pod_deleted, {}, "the new pod is managed from scratch"),
}
GLOBAL = {
    "operator crash mid-resize": (operator_crash, {}, "a new operator resumes from saved status"),
    "network cut to agents": (network_cut, {}, "original memory back; shrinks again when the network returns"),
    "API server frozen 30 s": (api_server_frozen, {}, "the service is unaffected; the operator recovers"),
    "node full, growth impossible": (node_full, {}, "the service keeps running inside its limit; growth reported as blocked"),
    "policy deleted while the operator is down": (policy_deleted_while_down, {}, "the finalizer waits; memory restored when it returns"),
}


def run(name, fn, kw, expected):
    c = None
    r = dict(scenario=name, expected=expected)
    try:
        c = Case(name.replace(" ", "-").replace(",", "").lower()[:40], **kw)
        r.update(recovery_s=fn(c), passed=True)
    except Exception as e:  # noqa: BLE001 - a failed scenario is a result.
        traceback.print_exc()
        r.update(passed=False, error=str(e)[:600])
    if c:
        try:
            r.update(impact=c.impact())
        except (RuntimeError, StopIteration):
            pass
        kubectl("-n", NS, "delete", "reclaimpolicy", c.name, "--ignore-not-found", "--timeout=30s", check=False)
        kubectl("-n", NS, "delete", "deploy", c.name, "--wait=false", check=False)
    say(r)
    return r


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--only", default="", help="substring of a scenario name")
    p.add_argument("--out", default="bench-faults.json")
    a = p.parse_args()
    env = environment()
    with Cluster(), cf.ThreadPoolExecutor(5) as pool:
        jobs = [pool.submit(run, n, *v) for n, v in LOCAL.items() if a.only in n]
        results = [j.result() for j in jobs]
        results += [run(n, *v) for n, v in GLOBAL.items() if a.only in n]
        if a.only in "invalid policy":
            invalid_policy(None)
            results.append(dict(scenario="invalid policy", expected="rejected by the API server", recovery_s=0, passed=True))
    if not a.only:
        save(a.out, {"environment": env, "parameters": QUICK, "scenarios": results})
    print(f"{sum(r['passed'] for r in results)}/{len(results)} scenarios behaved as expected")
    sys.exit(not all(r["passed"] for r in results))


if __name__ == "__main__":
    main()
