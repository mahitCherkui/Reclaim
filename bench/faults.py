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
QUICK = {"window": "5s", "cooldown": "5s", "agentTimeout": "12s", "resizeTimeout": "10s"}


def node(script):
    return sh("docker", "exec", NODE, "sh", "-c", script)


class Case:
    """One service under one policy, shrunk and ready for its fault."""

    def __init__(self, name, limit="Fixed", ready="shrunk", malloc=True, may_die=False, **spec):
        self.name, self.gaps, self.failures, self.probes, self.may_die = name, [], 0, 0, may_die
        objects = workload(name, True)
        if not malloc:  # A server without jemalloc.
            app = objects[0]["spec"]["template"]["spec"]["containers"][0]
            app.update(image="reclaim/agentd:dev", command=["sh", "-c", "sleep 3600"])
            app.pop("readinessProbe")
        apply(*objects)
        kubectl("-n", NS, "rollout", "status", f"deploy/{name}", "--timeout=60s")
        self.pod = pod_of(name)
        self.uid = self.get()["metadata"]["uid"]
        self.stop, self.killed_by_us = threading.Event(), False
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
        return node(f"curl -sf -m 60 -X POST 'http://{self.ip}:8080/burst?mb={mb}&hold_ms={hold_ms}&ramp_ms={ramp_ms}'" + (" || true" if self.may_die else ""))

    def burst_later(self, *args):
        threading.Thread(target=self.burst, args=args, daemon=True).start()

    def pid(self, comm):
        """Host PID of a process in this pod. The sidecar has two: the first only starts the second again, which does the work."""
        uid = self.uid.replace("-", "_")
        return node(f"for p in $(pgrep -f {comm}); do grep -q '{uid}' /proc/$p/cgroup 2>/dev/null && echo $p; done | " + ("tail -1" if comm == "reclaim-agentd" else "head -1"))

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
        # The counter starts again with the container, so a kill that ended it shows as its exit code.
        ended = app.get("lastState", {}).get("terminated") or {}
        killed = ended.get("reason") == "OOMKilled" or (ended.get("exitCode") == 137 and not self.killed_by_us)
        return dict(probes=self.probes, failed=self.failures, longest_gap_s=round(max(self.gaps, default=0), 2), app_restarts=app["restartCount"],
                    oom_kills=cgroup(self.pod)["oom_kills"] + killed)


def helm(*values):
    sh(ROOT / "bin/helm", "--kube-context", CONTEXT, "upgrade", "reclaim", ROOT / "deploy/helm/reclaim", "-n", "reclaim-system", "--reuse-values",
       *[x for v in values for x in ("--set", v)], "--wait")


def small(c):
    return lambda: c.applied()[0] < 200


MID = ("Purging", "Verifying", "Resizing")


def next_cycle(c, timeout=60, then=lambda: None):
    """Returns the moment a shrink is under way. A cycle can be over in a fraction of a second, so this follows every
    change of the status instead of looking now and then. `then` runs at that very moment."""
    p = subprocess.Popen(["kubectl", "--context", CONTEXT, "-n", NS, "get", "reclaimpolicy", c.name, "-w", "-o", "jsonpath={.status.pods[0].phase}{\"\\n\"}"],
                         stdout=subprocess.PIPE, text=True)
    late = threading.Timer(timeout, p.kill)
    late.start()
    try:
        for line in p.stdout:
            if line.strip() in MID:
                then()
                return
        raise AssertionError(f"no shrink within {timeout} s; state {c.state()}")
    finally:
        late.cancel()
        p.kill()
        p.wait()


def full(c):
    return lambda: c.applied()[0] == 768


def operator_crash(c):
    c.burst(600, 200)
    c.until(lambda: c.applied()[0] > 200, 20)
    # Freeze it first: only then is it certain that it is killed in the middle of a cycle.
    # A shell that already runs, because `docker exec` takes about as long to start as a cycle to finish.
    pid = node("pgrep -x operator").strip()
    shell = subprocess.Popen(["docker", "exec", "-i", "reclaim-control-plane", "sh"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)

    def freeze():
        shell.stdin.write(f"kill -STOP {pid}; echo done\n")
        shell.stdin.flush()
        shell.stdout.readline()
    try:
        for _ in range(5):
            next_cycle(c, 150, freeze)  # After a missed try the operator waits longer, up to 80 s: the pod looks as if it oscillated.
            if c.state().get("phase") in MID:
                break
            node(f"kill -CONT {pid}")
            c.burst(600, 200)
            c.until(lambda: c.applied()[0] > 200, 20)
        assert c.state().get("phase") in MID, "never caught in the middle"
    finally:
        shell.kill()
        shell.wait()
    node(f"kill -9 {pid}")
    return c.until(lambda: small(c)() and c.state().get("phase") in ("Stable", "Cooldown"), 90)


def sidecar_crash(c):
    first = c.pid("reclaim-agentd")
    node(f"kill -9 {first}")
    c.until(lambda: c.pid("reclaim-agentd").strip() not in ("", first.strip()), 30)
    assert not any(s["restartCount"] for s in c.get()["status"]["initContainerStatuses"]), "the container must go on, or the pod becomes unready"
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


def blocked(c):
    """Whether the policy says that a pod waits for memory it cannot get."""
    status = json.loads(kubectl("-n", NS, "get", "reclaimpolicy", c.name, "-o", "json")).get("status", {})
    return any(x["type"] == "GrowthBlocked" and x["status"] == "True" for x in status.get("conditions", []))


def fill_node():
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


def node_full(c):
    fill_node()
    try:
        c.burst_later(400, 25000)
        c.until(lambda: c.state().get("growing") and c.state().get("reason") in ("ResizeDeferred", "ResizeInfeasible") and blocked(c), 20)
        c.until(lambda: json.loads(node(f"curl -s http://{c.ip}:8080/stats"))["cgroup_current"] > 400 * MIB, 10)
    finally:
        kubectl("-n", NS, "delete", "pod", "filler", "--wait")
    took = c.until(lambda: c.applied()[0] > 400 and not blocked(c), 20)
    c.until(small(c), 90)
    return took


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
    c.until(lambda: c.state().get("phase") == "Backoff" or c.state().get("reason") == "UsageAboveTarget", 60)
    assert c.applied()[1] > 400, c.applied()
    kubectl("-n", NS, "exec", c.pod, "-c", "app", "--", "rm", "/run/reclaim/big")
    return c.until(lambda: c.applied()[1] < 250, 90)


def page_cache_fixed(c):
    """Cache that the kernel can drop is no reason to reserve memory. Reading a file again and again does not make its
    pages active on a kernel with the multi-generational LRU, like the one here, until memory runs short."""
    kubectl("-n", NS, "exec", c.pod, "-c", "app", "--", "dd", "if=/dev/zero", "of=/run/reclaim/big", "bs=1M", "count=350")
    kubectl("-n", NS, "exec", c.pod, "-c", "app", "--", "sync")
    for _ in range(3):
        kubectl("-n", NS, "exec", c.pod, "-c", "app", "--", "dd", "if=/run/reclaim/big", "of=/dev/null", "bs=1M")
    c.burst(300, 200)
    return c.until(lambda: small(c)() and json.loads(node(f"curl -s http://{c.ip}:8080/stats"))["cgroup_current"] > 300 * MIB, 60)


def recovers(c):
    """Time until the service answers and takes a large burst again, whatever happened to it."""
    t0 = time.monotonic()
    c.until(lambda: node(f"curl -sf -m 60 -X POST 'http://{c.ip}:8080/burst?mb=300&hold_ms=100' && echo done").endswith("done"), 120)
    return round(time.monotonic() - t0, 1)


def follow_no_operator(c):
    kubectl("-n", "reclaim-system", "scale", "deploy/reclaim-operator", "--replicas=0")
    try:
        c.until(lambda: not kubectl("-n", "reclaim-system", "get", "pod", "-l", "app.kubernetes.io/name=reclaim", "-o", "name"), 40)
        c.burst(300, 500)
        time.sleep(3)
    finally:
        kubectl("-n", "reclaim-system", "scale", "deploy/reclaim-operator", "--replicas=1")
        kubectl("-n", "reclaim-system", "rollout", "status", "deploy/reclaim-operator", "--timeout=60s")
    return recovers(c)


def follow_api_frozen(c):
    node("kill -STOP $(pgrep -f ^kube-apiserver)")
    try:
        c.burst(300, 500)
        time.sleep(3)
    finally:
        node("kill -CONT $(pgrep -f ^kube-apiserver)")
    return recovers(c)


def follow_node_full(c):
    fill_node()
    try:
        c.burst(400, 500)
        time.sleep(3)
    finally:
        kubectl("-n", NS, "delete", "pod", "filler", "--wait")
    return recovers(c)


def certificates_replaced(c):
    """A new CA and new certificates for both sides, without restarting anything. Then every connection is cut, so
    that the new ones must be used."""
    def agent():
        return next(s["restartCount"] for s in c.get()["status"]["initContainerStatuses"] if s["name"] == "reclaim-agent")

    def operator():
        return kubectl("-n", "reclaim-system", "get", "pod", "-l", "app.kubernetes.io/name=reclaim", "-o", "jsonpath={.items[*].metadata.uid}{.items[*].status.containerStatuses[0].restartCount}")

    def authority():
        return kubectl("-n", NS, "get", "secret", "reclaim-agent-tls", "-o", "jsonpath={.data.ca\\.crt}")

    def mounted():
        return node(f"base64 -w0 /var/lib/kubelet/pods/{c.uid}/volumes/kubernetes.io~secret/tls/ca.crt")
    before, old = (agent(), operator()), authority()
    kubectl("-n", "reclaim-system", "delete", "secret", "reclaim-operator-tls")
    kubectl("-n", NS, "delete", "secret", "reclaim-agent-tls")
    helm()
    assert authority() != old
    # Open connections go on with the old certificates, so this costs nothing.
    end = time.monotonic() + 180
    while mounted() != authority():
        assert small(c)() and time.monotonic() < end
        time.sleep(1)
    time.sleep(75)  # The sidecar looks once a minute.
    assert small(c)()
    rule = "-p tcp --dport 9443 -j REJECT --reject-with tcp-reset"
    node(f"iptables -I FORWARD {rule}")
    time.sleep(3)
    node(f"iptables -D FORWARD {rule}")
    c.burst_later(300, 20000)
    took = c.until(lambda: c.applied()[0] > 300 and not c.state().get("message"), 30)
    c.until(small(c), 90)
    assert before == (agent(), operator()), "something restarted"
    return took


def quota_reached(c):
    """The namespace may not request more, so the API server refuses the growth."""
    apply({"apiVersion": "v1", "kind": "ResourceQuota", "metadata": {"name": "tight"}, "spec": {"hard": {"requests.memory": f"{int(c.applied()[0]) + SIDECAR_MB + 20}Mi"}}})
    try:
        c.burst_later(300, 15000)
        c.until(lambda: c.state().get("reason") == "GrowthRejected", 15)
        assert small(c)()
    finally:
        kubectl("-n", NS, "delete", "resourcequota", "tight", "--wait")
    return c.until(lambda: c.applied()[0] > 300, 30)


FAKE_PROMETHEUS = r"""
use IO::Socket::INET; $SIG{CHLD}="IGNORE";
my $s = IO::Socket::INET->new(LocalPort=>9090, Listen=>9, ReuseAddr=>1) or die $!;
while (my $c = $s->accept) {
  my $n = 0; while (my $l = <$c>) { $n = $1 if $l =~ /^content-length: *(\d+)/i; last if $l =~ /^\r?\n$/ } read($c, my $body, $n) if $n;
  my $j = qq({"status":"success","data":{"resultType":"scalar","result":[1,"$ARGV[0]"]}});
  print $c "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: ".length($j)."\r\n\r\n$j"; close $c;
}
"""


def objective_missed(c):
    """Prometheus dies, then comes back and says the objective is missed. In both cases nothing may shrink."""
    def prometheus(value):
        apply({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "prometheus", "labels": {"app": "prometheus"}}, "spec": {"terminationGracePeriodSeconds": 0, "containers": [{
            "name": "x", "image": "reclaim/agentd:dev", "imagePullPolicy": "Never", "command": ["perl", "-e", FAKE_PROMETHEUS, str(value)], "resources": resources(32)}]}})
        kubectl("-n", NS, "wait", "--for=condition=Ready", "pod/prometheus", "--timeout=30s")

    def guard():
        return json.loads(kubectl("-n", NS, "get", "reclaimpolicy", c.name, "-o", "json")).get("status", {}).get("guard", {}).get("state")
    apply({"apiVersion": "v1", "kind": "Service", "metadata": {"name": "prometheus"}, "spec": {"selector": {"app": "prometheus"}, "ports": [{"port": 9090}]}})
    prometheus(10)
    helm(f"prometheusURL=http://prometheus.{NS}:9090")
    try:
        apply(policy(c.name, "Enforce", **{**QUICK, "guard": {"query": "latency", "max": "100"}}))
        c.until(lambda: guard() == "Closed" and small(c)(), 60)
        kubectl("-n", NS, "delete", "pod", "prometheus", "--wait")
        c.until(lambda: guard() == "Blind", 90)
        c.burst_later(300, 4000)
        c.until(lambda: c.applied()[0] > 300, 20)  # Growth does not wait for Prometheus.
        c.holds(lambda: c.applied()[0] > 300, 25)
        prometheus(900)
        took = c.until(lambda: guard() == "Open" and full(c)(), 90)
        c.holds(full(c), 20)
    finally:
        helm("prometheusURL=")
    return took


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


def app_crash(c):
    """The service itself dies while small. Its replacement starts in the same pod, at the small size."""
    c.killed_by_us = True
    node(f"kill -9 {c.pid('burstd')}")
    c.until(lambda: any(s["restartCount"] for s in c.get()["status"]["containerStatuses"] if s["name"] == "app"), 30)
    c.until(lambda: node(f"curl -sf -m 2 http://{c.ip}:8080/healthz"), 30)
    t0 = time.monotonic()
    c.burst_later(300, 4000)
    c.until(lambda: c.applied()[0] > 300, 60)
    return round(time.monotonic() - t0, 1)


def agent_dies_while_purging(c):
    pid = c.pid("reclaim-agentd")
    c.burst(600, 200)
    next_cycle(c)
    node(f"kill -9 {pid}")
    return c.until(lambda: small(c)() and c.state().get("phase") in ("Stable", "Cooldown"), 90)


def conflicting_writes(c):
    """Something else writes to the pod and the policy all the time, so the operator's versions are always stale."""
    done = threading.Event()

    def write(kind, name):
        i = 0
        while not done.is_set():
            i += 1
            kubectl("-n", NS, "annotate", kind, name, f"bench/noise={i}", "--overwrite", check=False)

    for args in (("pod", c.pod), ("reclaimpolicy", c.name)):
        threading.Thread(target=write, args=args, daemon=True).start()
    try:
        c.burst_later(300, 3000)
        took = c.until(lambda: c.applied()[0] > 300, 30)
        c.until(small(c), 60)
    finally:
        done.set()
    return took


def burst_storm(c):
    """Twenty large bursts in a row: must not become twenty resizes."""
    before = total(operator_metrics(), "reclaim_resizes_total", policy=c.name)
    for _ in range(20):
        c.burst(500, 200)
        time.sleep(1)
    resizes = total(operator_metrics(), "reclaim_resizes_total", policy=c.name) - before
    assert resizes <= 6, f"{resizes} resizes"
    return c.until(small(c), 90)


def stale_prediction(c):
    """Regular bursts teach a rhythm, which then stops. Growth for bursts that no longer come must end."""
    for _ in range(9):
        c.burst(400, 300)
        time.sleep(20)
    grown = lambda: total(operator_metrics(), "reclaim_resizes_total", policy=c.name, direction="grow")  # noqa: E731
    time.sleep(40)
    before = grown()
    c.holds(lambda: grown() - before <= 1, 60)
    return c.until(small(c), 30)


def many_at_once(c):
    """Every service bursts at the same moment."""
    others = [Case(f"together-{i}") for i in range(5)]
    everyone = [c, *others]
    for x in everyone:
        x.burst_later(500, 6000)
    took = max(x.until(lambda x=x: x.applied()[0] > 500, 30) for x in everyone)
    for x in everyone:
        x.until(small(x), 90)
    for x in others:
        impact = x.impact()
        assert impact["app_restarts"] == impact["oom_kills"] == 0, impact
        kubectl("-n", NS, "delete", f"reclaimpolicy/{x.name}", f"deploy/{x.name}", "--wait=false")
    return took


def leader_failover(c):
    """Two operators; the leader dies without giving up its lease."""
    def ready():
        return kubectl("-n", "reclaim-system", "get", "deploy", "reclaim-operator", "-o", "jsonpath={.status.readyReplicas}")

    def leader():
        return kubectl("-n", "reclaim-system", "get", "lease", "reclaim-operator.reclaim.dev", "-o", "jsonpath={.spec.holderIdentity}")
    kubectl("-n", "reclaim-system", "scale", "deploy/reclaim-operator", "--replicas=2")
    try:
        c.until(lambda: ready() == "2", 60)
        old = leader()
        node(f"kill -9 $(for p in $(pgrep -x operator); do grep -qs {old.split('_')[0]} /proc/$p/environ && echo $p; done)")
        t0 = time.monotonic()
        c.until(lambda: leader() != old, 60)
        c.burst_later(300, 6000)
        c.until(lambda: c.applied()[0] > 300, 30)
        took = round(time.monotonic() - t0, 1)
        c.until(small(c), 60)
    finally:
        kubectl("-n", "reclaim-system", "scale", "deploy/reclaim-operator", "--replicas=1")
    return took


def operator_frozen(c):
    """The operator stops for 25 s and wakes up with old readings and expired calls."""
    pid = node("pgrep -x operator").strip()
    node(f"kill -STOP {pid}")
    try:
        c.burst(500, 1000)
        time.sleep(24)
        assert small(c)(), "nothing can have resized the pod"
    finally:
        node(f"kill -CONT {pid}")
    c.burst_later(300, 20000)
    took = c.until(lambda: c.applied()[0] > 300, 60)
    c.until(small(c), 90)
    return took


LOCAL = {  # Can run side by side.
    "sidecar crash": (sidecar_crash, {}, "restarts alone; the next burst still grows the pod"),
    "agent frozen": (agent_frozen, {}, "after agentTimeout the pod gets its original memory back"),
    "slow metrics": (slow_metrics, {}, "short silences change nothing"),
    "library unreachable": (library_lost, {}, "no blind shrink; original memory back; shrinks again once fixed"),
    "memory spike after a shrink": (instant_spike, {}, "no OOM kill (limit never moved); request grows"),
    "unsupported allocator": (no_jemalloc, {"malloc": False, "ready": "no"}, "never resized; status says why"),
    "resize by someone else": (outside_resize, {}, "accepted, no fight"),
    "page cache above the target": (page_cache, {"limit": "Follow", "ready": "no"}, "the shrink is refused, retried with backoff, and works once the cache is gone"),
    "page cache, limit fixed": (page_cache_fixed, {}, "cache the kernel can drop does not stop the shrink"),
    "service crash while small": (app_crash, {"restarts": 1}, "restarts at the small request and grows with its next burst"),
    "agent crash during a cycle": (agent_dies_while_purging, {}, "the cycle starts over and completes"),
    "pod and policy written to nonstop": (conflicting_writes, {}, "conflicts are retried; growth and shrink still happen"),
    "20 large bursts in a row": (burst_storm, {}, "one growth, not twenty resizes"),
    "rhythm that stops": (stale_prediction, {"strategy": "Learned"}, "growth ahead of bursts that no longer come ends by itself"),
    "pod deleted mid-cycle": (pod_deleted, {}, "the new pod is managed from scratch"),
}
GLOBAL = {
    "operator crash mid-resize": (operator_crash, {}, "a new operator resumes from saved status"),
    "operator frozen 25 s": (operator_frozen, {}, "nothing is resized on old readings; reacts again when it wakes up"),
    "leader killed, second operator ready": (leader_failover, {}, "the second takes over after the lease and reacts"),
    "six services burst together": (many_at_once, {}, "all grow; none restarts"),
    "network cut to agents": (network_cut, {}, "original memory back; shrinks again when the network returns"),
    "API server frozen 30 s": (api_server_frozen, {}, "the service is unaffected; the operator recovers"),
    "node full, growth impossible": (node_full, {}, "the service keeps running inside its limit; growth reported as blocked"),
    "all certificates replaced": (certificates_replaced, {}, "nothing changes while connections last; after all are cut, new ones use the new certificates; nothing restarts"),
    "quota reached": (quota_reached, {}, "the refusal is reported, the service works, growth succeeds once there is room"),
    "objective unknown, then missed": (objective_missed, {}, "while it cannot be read, growth works and nothing shrinks; once missed, original memory back"),
    "Follow: burst without an operator": (follow_no_operator, {"limit": "Follow", "may_die": True}, "the limit cannot rise, so the service may be killed; it recovers"),
    "Follow: burst with the API server frozen": (follow_api_frozen, {"limit": "Follow", "may_die": True}, "the limit cannot rise, so the service may be killed; it recovers"),
    "Follow: burst on a full node": (follow_node_full, {"limit": "Follow", "may_die": True}, "the limit cannot rise, so the service may be killed; it recovers"),
    "policy deleted while the operator is down": (policy_deleted_while_down, {}, "the finalizer waits; memory restored when it returns"),
}


def run(name, fn, kw, expected):
    """A scenario passes if it does what it says and the service comes through: unless it says otherwise, no
    restart, no OOM kill and at most three failed probes."""
    c, kw = None, dict(kw)
    restarts = kw.pop("restarts", 0)
    r = dict(scenario=name, expected=expected)
    try:
        c = Case(name.replace(" ", "-").replace(",", "").replace(":", "").lower()[:40], **kw)
        r.update(recovery_s=fn(c), passed=True)
    except Exception as e:  # noqa: BLE001 - a failed scenario is a result.
        traceback.print_exc()
        r.update(passed=False, error=str(e)[:600])
    if c:
        try:
            r.update(impact=c.impact())
        except (RuntimeError, StopIteration, KeyError):
            r.update(passed=False, error=r.get("error", "the impact could not be read"))
        i = r.get("impact")
        if i and r["passed"] and not c.may_die and (i["app_restarts"] != restarts or i["oom_kills"] or (not restarts and i["failed"] > 3)):
            r.update(passed=False, error=f"the service did not come through: {i}")
        kubectl("-n", NS, "delete", "reclaimpolicy", c.name, "--ignore-not-found", "--timeout=30s", check=False)
        kubectl("-n", NS, "delete", "deploy", c.name, "--wait=false", check=False)
    say(r)
    return r


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--only", default="", help="parts of scenario names, separated by commas")
    p.add_argument("--out", default="bench-faults.json")
    a = p.parse_args()
    def chosen(name):
        return any(part in name for part in a.only.split(","))
    env = environment()
    with Cluster(), cf.ThreadPoolExecutor(5) as pool:
        jobs = [pool.submit(run, n, *v) for n, v in LOCAL.items() if chosen(n)]
        results = [j.result() for j in jobs]
        results += [run(n, *v) for n, v in GLOBAL.items() if chosen(n)]
        if chosen("invalid policy"):
            invalid_policy(None)
            results.append(dict(scenario="invalid policy", expected="rejected by the API server", recovery_s=0, passed=True))
    if not a.only:
        save(a.out, {"environment": env, "parameters": QUICK, "scenarios": results})
    print(f"{sum(r['passed'] for r in results)}/{len(results)} scenarios behaved as expected")
    sys.exit(not all(r["passed"] for r in results))


if __name__ == "__main__":
    main()
