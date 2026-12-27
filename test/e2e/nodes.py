#!/usr/bin/env python3
"""End-to-end test on several nodes, in a kind cluster of its own that it creates and deletes.

Every node may give its pods only 2 GiB, so nodes really fill up. Checks what one node cannot show:
freed room is used by pods that did not fit before, a standby takes over when the leader's pod or
whole node goes, and pods of a lost node come back. It also overfills the nodes on purpose and records
what happens. That part has no right answer. Needs `make images`. Takes about 5 minutes.

With --limit PERCENT it instead overfills the nodes several times without and with that
maxNodeSavingsPercent, and writes results/bench-nodelimit.json. Takes about 15 minutes.
"""
import argparse
import concurrent.futures as cf
import json
import pathlib
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[2] / "experiments"))
from common import MIB, ROOT, VERSIONS, environment, http, save, sh  # noqa: E402

NAME, NS, SYSTEM, PORT = "reclaim-nodes", "shop", "reclaim-system", 18930
WORKERS, ROOM_MB, MAX_MB, PODS = 3, 2048, 512, 15
API = f"http://127.0.0.1:{PORT}"
CONFIG = pathlib.Path(tempfile.gettempdir()) / f"{NAME}.kubeconfig"  # The user's own current context stays as it is.
START = time.time()

# What a user has before Reclaim: nothing in it knows about it.
MANIFEST = f"""
apiVersion: apps/v1
kind: Deployment
metadata: {{name: web}}
spec:
  replicas: {PODS}
  selector: {{matchLabels: {{app: web}}}}
  template:
    metadata: {{labels: {{app: web}}}}
    spec:
      terminationGracePeriodSeconds: 0
      enableServiceLinks: false
      topologySpreadConstraints:
        - {{maxSkew: 1, topologyKey: kubernetes.io/hostname, whenUnsatisfiable: DoNotSchedule, nodeTaintsPolicy: Honor, labelSelector: {{matchLabels: {{app: web}}}}}}
      # Leave a lost node after seconds, not after the default five minutes.
      tolerations:
        - {{key: node.kubernetes.io/unreachable, operator: Exists, effect: NoExecute, tolerationSeconds: 5}}
        - {{key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 5}}
      containers:
        - name: app
          image: reclaim/burstd:dev
          imagePullPolicy: Never
          env: [{{name: BURSTD_LIVE_MB, value: "32"}}]
          readinessProbe: {{tcpSocket: {{port: 8080}}, periodSeconds: 2}}
          resources: {{requests: {{cpu: 20m, memory: {MAX_MB}Mi}}, limits: {{memory: {MAX_MB}Mi}}}}
"""


def say(text):
    print(f"[{time.time() - START:5.1f}s] {text}", flush=True)


def kubectl(*args, **kw):
    return sh("kubectl", "--kubeconfig", CONFIG, *args, **kw)


def until(what, check, timeout=60):
    """Waits for `check` and returns (its value, seconds waited)."""
    start = time.time()
    while time.time() < start + timeout:
        value = check()
        if value:
            took = round(time.time() - start, 1)
            say(f"ok: {what} ({took} s)")
            return value, took
        time.sleep(0.3)
    raise AssertionError(f"timed out: {what}\n{kubectl('get', 'pods', '-A', '-o', 'wide', check=False)}\n{kubectl('-n', NS, 'get', 'rp', check=False)}")


def pods(ns=NS, label="app=web"):
    items = json.loads(kubectl("-n", ns, "get", "pods", "-l", label, "-o", "json"))["items"]
    return [p for p in items if not p["metadata"].get("deletionTimestamp") and p["status"].get("phase") in ("Pending", "Running")]


def ready(p):
    return any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))


def request_mb(p):
    c = next((c for c in p["status"].get("containerStatuses", []) if c["name"] == "app"), {})
    return int(c.get("resources", {}).get("requests", {}).get("memory", "0Mi").removesuffix("Mi"))


def small(items):
    return [p for p in items if ready(p) and request_mb(p) < 200]


def per_node(items):
    out = {}
    for p in items:
        out[p["spec"].get("nodeName")] = out.get(p["spec"].get("nodeName"), 0) + 1
    return out


def leader():
    """Pod that holds the operator's lease, or None between two leaders."""
    holder = kubectl("-n", SYSTEM, "get", "lease", "reclaim-operator.reclaim.dev", "-o", "jsonpath={.spec.holderIdentity}", check=False)
    return holder.split("_")[0] or None


def operators():
    return {p["metadata"]["name"]: p for p in pods(SYSTEM, "app.kubernetes.io/name=reclaim")}


def burst(items, mb, hold_ms):
    """Every pod bursts at the same moment. Returns at once, with one future per pod that says whether it worked."""
    def one(p):
        try:
            return http("POST", f"{API}/api/v1/namespaces/{NS}/pods/{p['metadata']['name']}:8080/proxy/burst?mb={mb}&ramp_ms=2000&hold_ms={hold_ms}", timeout=60)[0] == 200
        except OSError:
            return False
    pool = cf.ThreadPoolExecutor(len(items))
    return [pool.submit(one, p) for p in items]


def grows(items, what):
    """All pods burst. Each must get a larger request, and no container may restart."""
    before = {p["metadata"]["uid"]: restarts(p) for p in items}
    calls = burst(items, 200, 3000)
    failed = sum(not c.result() for c in calls)
    names = {p["metadata"]["name"] for p in items}
    # Bursts have ended by now, but the cooldown keeps the larger request for a while.
    until(what, lambda: all(request_mb(p) >= 200 for p in pods() if p["metadata"]["name"] in names), 20)
    after = {p["metadata"]["uid"]: restarts(p) for p in pods()}
    assert failed == 0 and all(after.get(u) == n for u, n in before.items()), (failed, before, after)


def restarts(p):
    return sum(c["restartCount"] for c in p["status"].get("containerStatuses", []) + p["status"].get("initContainerStatuses", []))


def blocked():
    """Pods that the operator's metrics report as waiting for room."""
    name = leader()
    text = http("GET", f"{API}/api/v1/namespaces/{SYSTEM}/pods/{name}:8080/proxy/metrics")[1] if name else ""
    return sum(line.startswith("reclaim_growth_blocked{") and line.endswith(" 1") for line in str(text).splitlines())


def create():
    total = int(sh("docker", "info", "--format", "{{.MemTotal}}"))
    # Every kind node believes that it has all of the memory. Reserving the rest leaves ROOM_MB for
    # pods, and the kubelet enforces that with a cgroup limit, as on a real node of that size.
    reserved = total // MIB - ROOM_MB - 100
    assert reserved > 0, "Docker needs more memory"
    patch = f"kind: KubeletConfiguration\nsystemReserved: {{memory: {reserved}Mi}}\nevictionHard: {{memory.available: 100Mi, nodefs.available: 0%, imagefs.available: 0%}}\n"
    config = {"kind": "Cluster", "apiVersion": "kind.x-k8s.io/v1alpha4", "kubeadmConfigPatches": [patch],
              "nodes": [{"role": "control-plane"}] + [{"role": "worker"}] * WORKERS}
    sh("kind", "delete", "cluster", "--name", NAME, "--kubeconfig", CONFIG)
    try:
        sh("kind", "create", "cluster", "--name", NAME, "--image", VERSIONS["KIND_NODE_IMAGE"], "--kubeconfig", CONFIG, "--config", "-", "--wait", "180s", input=json.dumps(config))
    except RuntimeError as e:
        raise SystemExit(f"{str(e)[-1500:]}\n\nIf the kubelet is what failed: the nodes of all kind clusters share fs.inotify.max_user_instances, which is only 128 on many "
                         "systems. Stop other clusters (docker stop reclaim-control-plane) or raise it: https://kind.sigs.k8s.io/docs/user/known-issues/") from None
    sh("kind", "load", "docker-image", "reclaim/burstd:dev", "reclaim/agentd:dev", "reclaim/operator:dev", "--name", NAME)
    say(f"cluster with {WORKERS} workers, {ROOM_MB} MiB for pods on each")
    kubectl("create", "namespace", NS)
    # The chart's own defaults, unlike `make install`: this is what a user gets.
    sh(ROOT / "bin/helm", "--kubeconfig", CONFIG, "install", "reclaim", ROOT / "deploy/helm/reclaim", "-n", SYSTEM, "--create-namespace",
       "--set", f"agentTLS.agentNamespaces={{{NS}}}", "--wait", "--timeout", "120s")


POLICY = {"apiVersion": "reclaim.dev/v1alpha1", "kind": "ReclaimPolicy", "metadata": {"name": "web"}, "spec": {
    "selector": {"matchLabels": {"app": "web"}}, "containerName": "app", "mode": "Enforce", "minMemory": "96Mi", "maxMemory": f"{MAX_MB}Mi",
    "window": "8s", "cooldown": "5s", "resizeTimeout": "20s", "agentTimeout": "15s", "maxConcurrentShrinks": 5}}


def attach():
    attached = sh("go", "-C", ROOT / "operator", "run", "./cmd/reclaimctl", "inject", "-image", "reclaim/agentd:dev", input=MANIFEST)
    kubectl("-n", NS, "apply", "-f", "-", input=attached)


def freed(items):
    """MiB that the pods of the fullest node request less than they originally did."""
    out = {}
    for p in items:
        if p["spec"].get("nodeName"):
            app = next(c for c in p["spec"]["containers"] if c["name"] == "app")
            out[p["spec"]["nodeName"]] = out.get(p["spec"]["nodeName"], 0) + MAX_MB - int(app["resources"]["requests"]["memory"].removesuffix("Mi"))
    return max(out.values(), default=0)


def settled(seconds=20):
    """Waits until the same pods have been ready, with the same requests, for a while. Returns them and the most that was freed on a node."""
    last, since, most, end = None, time.time(), 0, time.time() + 240
    while time.time() < end:
        items = pods()
        most = max(most, freed(items))
        now = sorted((p["metadata"]["uid"], request_mb(p)) for p in items if ready(p))
        if now != last:
            last, since = now, time.time()
        elif now and time.time() - since >= seconds:
            return [p for p in items if ready(p)], most
        time.sleep(1)
    raise AssertionError(f"never settled: {last}")


def losses(before, after):
    """Why a pod that was ready lost its containers, once per loss. A container that waits for its restart counts too."""
    if after is None:
        return ["pod deleted"]
    if after["status"].get("phase") in ("Failed", "Succeeded"):
        return ["pod evicted"]  # A server never ends by itself. One that handles SIGTERM ends as Succeeded.
    old = {c["name"]: c["restartCount"] for c in before["status"].get("containerStatuses", []) + before["status"].get("initContainerStatuses", [])}
    out = []
    for c in after["status"].get("containerStatuses", []) + after["status"].get("initContainerStatuses", []):
        waits = c["name"] in ("app", "reclaim-agent") and "running" not in c["state"]
        ended = c["state"].get("terminated") or c.get("lastState", {}).get("terminated") or {}
        out += [f"{c['name']}: exit code {ended.get('exitCode')}"] * (c["restartCount"] - old[c["name"]] + waits)
    if not out and not ready(after):
        out.append("not ready again, no container ended")
    return out


def set_limit(percent):
    sh(ROOT / "bin/helm", "--kubeconfig", CONFIG, "upgrade", "reclaim", ROOT / "deploy/helm/reclaim", "-n", SYSTEM, "--reuse-values",
       "--set", f"maxNodeSavingsPercent={percent}", "--wait", "--timeout", "120s")


def compare(percent):
    """Overfills the nodes without and with a limit on what may be freed per node. Losses are rare with it, so that takes more rounds."""
    out = []
    attach()
    kubectl("-n", NS, "apply", "-f", "-", input=json.dumps(POLICY))
    for limit, rounds in ((0, 4), (percent, 12)):
        kubectl("-n", NS, "scale", "deploy/web", "--replicas=0")
        # A deployment leaves evicted pods behind.
        kubectl("-n", NS, "delete", "pods", "--field-selector=status.phase=Failed", "--wait=false")
        kubectl("-n", NS, "delete", "pods", "--field-selector=status.phase=Succeeded", "--wait=false")
        until("no pods are left", lambda: not json.loads(kubectl("-n", NS, "get", "pods", "-o", "json"))["items"])
        set_limit(limit)
        kubectl("-n", NS, "scale", "deploy/web", f"--replicas={PODS}")
        runs, (items, most) = [], settled()
        for _ in range(rounds):
            before = {p["metadata"]["uid"]: p for p in items}
            calls = burst(items, 440, 10_000)
            failed = sum(not c.result() for c in calls)
            items, seen = settled()  # Only now has everything that died been restarted or replaced.
            most = max(most, seen)
            after = {p["metadata"]["uid"]: p for p in json.loads(kubectl("-n", NS, "get", "pods", "-o", "json"))["items"]}
            lost = [x for u, p in before.items() for x in losses(p, after.get(u))]
            runs.append({"pods": len(before), "failed_bursts": failed, "lost": len(lost), "reasons": sorted(lost)})
            say(f"limit {limit}%: {runs[-1]}")
        out.append({"limit_percent": limit, "most_freed_on_a_node_mib": most, "runs": runs})
        if limit:
            assert most <= ROOM_MB * limit / 100 + 1, f"{most} MiB freed on one node"
    return out


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--keep", action="store_true", help="leave the cluster running")
    p.add_argument("--limit", type=int, metavar="PERCENT", help="compare with and without this maxNodeSavingsPercent")
    a = p.parse_args()
    env, out, proxy = environment(), {}, None
    try:
        create()
        nodes = {p["spec"]["nodeName"] for p in operators().values()}
        assert len(operators()) == 2 and len(nodes) == 2, f"want two operators on two nodes, got {nodes}"
        say("ok: two operators on two nodes")
        proxy = subprocess.Popen(["kubectl", "--kubeconfig", CONFIG, "proxy", f"--port={PORT}"], stdout=subprocess.DEVNULL)

        if a.limit:
            result = compare(a.limit)
            save("bench-nodelimit.json", {"environment": env, "parameters": {"workers": WORKERS, "room_mib": ROOM_MB, "max_mib": MAX_MB, "pods_wanted": PODS, "burst_mib": 440}, "results": result})
            say("PASS")
            return
        attach()
        until("the nodes fill up", lambda: len([p for p in pods() if ready(p)]) == 3 * WORKERS, 90)
        time.sleep(10)  # A tenth pod would be ready by now.
        fits = len([p for p in pods() if ready(p)])
        assert fits == 3 * WORKERS and len(pods()) == PODS, (fits, len(pods()))
        say(f"ok: {fits} of {PODS} pods fit, {PODS - fits} wait")

        kubectl("-n", NS, "apply", "-f", "-", input=json.dumps(POLICY))
        items, most = settled()
        assert fits < len(items) < PODS and most <= ROOM_MB * 0.15 + 1, (len(items), most)
        say(f"ok: with the default limit per node {len(items)} pods run, and at most {most} MiB are freed on a node")
        out["default_limit"] = {"pods": len(items), "most_freed_on_a_node_mib": most}
        set_limit(0)  # From here on nodes are to be filled as far as possible.
        until("two operators again", lambda: len([p for p in operators().values() if ready(p)]) == 2)
        _, took = until(f"all {PODS} pods run in the room that was freed", lambda: len(small(pods())) == PODS, 180)
        assert set(per_node(pods()).values()) == {PODS // WORKERS}, per_node(pods())
        out["capacity"] = {"pods_without": fits, "pods_with": PODS, "all_running_after_s": took}  # After the limit was lifted.

        grows(pods(), "every pod on every node grows when all burst at once")
        until("all shrink again", lambda: len(small(pods())) == PODS, 90)

        old = leader()
        kubectl("-n", SYSTEM, "delete", "pod", old, "--wait=false")
        _, took = until("the standby leads after the leader's pod is deleted", lambda: leader() not in (None, old))
        out["leader_deleted_takeover_s"] = took
        until("two operators again", lambda: len([p for p in operators().values() if ready(p)]) == 2)

        old, node = leader(), operators()[leader()]["spec"]["nodeName"]
        kubectl("drain", node, "--ignore-daemonsets", "--delete-emptydir-data", "--pod-selector", "app.kubernetes.io/name=reclaim", "--timeout=60s")
        until("the standby leads after a drain", lambda: leader() not in (None, old))
        kubectl("uncordon", node)
        until("two operators again", lambda: len([p for p in operators().values() if ready(p)]) == 2)
        grows(pods(), "every pod grows under the new leader")
        until("all shrink again", lambda: len(small(pods())) == PODS, 90)

        # Five pods that want 440 MiB more each do not fit in 2 GiB. Reclaim let them in, so what happens?
        items = pods()
        before = {p["metadata"]["uid"]: restarts(p) for p in items}
        most_blocked = 0
        say("every pod bursts by 440 MiB for 10 s, more than the nodes have")
        calls = burst(items, 440, 10_000)
        end = time.time() + 25
        while time.time() < end:
            most_blocked = max(most_blocked, blocked())
            time.sleep(1)
        failed = sum(not c.result() for c in calls)
        now = json.loads(kubectl("-n", NS, "get", "pods", "-o", "json"))["items"]
        dead, killed = [p["status"].get("reason", "Failed") for p in now if p["status"].get("phase") == "Failed"], {}
        for p in now:
            for c in p["status"].get("containerStatuses", []) + p["status"].get("initContainerStatuses", []):
                ended = c.get("lastState", {}).get("terminated") or {}
                if c["restartCount"] and p["metadata"]["uid"] in before:
                    killed.setdefault(f"{c['name']}: {ended.get('reason')}, exit code {ended.get('exitCode')}", []).append(c["restartCount"])
        out["overfilled"] = {"pods": len(items), "failed_bursts": failed, "restarts": {k: sum(v) for k, v in killed.items()},
                             "pods_evicted_or_failed": dead, "most_pods_reported_blocked": most_blocked}
        say(f"found: {out['overfilled']}")
        _, took = until(f"all {PODS} pods run and are small again after it", lambda: len(small(pods())) == PODS, 240)
        out["overfilled"]["recovered_after_s"] = took

        old = leader()
        node = operators()[old]["spec"]["nodeName"]
        survivors = [p for p in pods() if p["spec"]["nodeName"] != node]
        say(f"stopping {node}, which runs the leader and {PODS - len(survivors)} pods")
        sh("docker", "kill", node)  # Not `docker stop`: that can let the leader give up its lease in time.
        _, took = until("the standby leads after the leader's node is lost", lambda: leader() not in (None, old), 90)
        out["node_lost_takeover_s"] = took
        grows(survivors, "pods on the other nodes still grow")
        _, took = until(f"all {PODS} pods run on the {WORKERS - 1} nodes that are left", lambda: len([p for p in small(pods()) if p["spec"]["nodeName"] != node]) == PODS, 300)
        out["node_lost_all_pods_back_s"] = took
        save("e2e-nodes.json", {"environment": env, "parameters": {"workers": WORKERS, "room_mib": ROOM_MB, "max_mib": MAX_MB, "pods": PODS}, "results": out})
        say("PASS")
    finally:
        if proxy:
            proxy.terminate()
        if not a.keep:
            sh("kind", "delete", "cluster", "--name", NAME, "--kubeconfig", CONFIG, check=False)
            CONFIG.unlink(missing_ok=True)


if __name__ == "__main__":
    main()
