"""Shared parts of the benchmarks: deploying a workload under one arm, sampling, traffic."""
import calendar
import json
import pathlib
import re
import subprocess
import sys
import threading
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[1] / "experiments"))
from common import CONTEXT, MIB, RESULTS, ROOT, environment, http, kubectl, med, save, sh, spread  # noqa: E402,F401

NS, PORT = "reclaim-bench", 18920
API = f"http://127.0.0.1:{PORT}"
PODS = f"{API}/api/v1/namespaces/{NS}/pods"
TUNED = "background_thread:true,dirty_decay_ms:1000"
MAX_MB, SIDECAR_MB, SIDECAR_LIMIT_MB = 768, 16, 32
# Timings are compressed so many cycles fit into minutes, and traffic is compressed with them.
POLICY = {"minMemory": "128Mi", "maxMemory": f"{MAX_MB}Mi", "window": "15s", "cooldown": "10s",
          "resizeTimeout": "20s", "agentTimeout": "20s"}


def say(text):
    print(f"{time.strftime('%H:%M:%S')} {text}", flush=True)


def apply(*objects, ns=NS):
    kubectl("-n", ns, "apply", "-f", "-", input=json.dumps({"apiVersion": "v1", "kind": "List", "items": list(objects)}))


class Cluster:
    """Namespace, certificates and API proxy for one benchmark; removes its namespace at the end."""

    def __enter__(self):
        kubectl("delete", "namespace", NS, "--ignore-not-found", "--wait")
        kubectl("create", "namespace", NS)
        sh(ROOT / "bin/helm", "--kube-context", CONTEXT, "upgrade", "reclaim", ROOT / "deploy/helm/reclaim", "-n", "reclaim-system",
           "--reuse-values", "--set", f"agentTLS.agentNamespaces={{default,{NS}}}", "--wait")
        self.proxy = subprocess.Popen(["kubectl", "--context", CONTEXT, "proxy", f"--port={PORT}"], stdout=subprocess.DEVNULL)
        time.sleep(1)
        return self

    def __exit__(self, *_):
        kubectl("-n", NS, "delete", "reclaimpolicies", "--all", "--timeout=60s", check=False)
        kubectl("delete", "namespace", NS, "--wait=false", check=False)
        self.proxy.terminate()


def resources(request_mb, limit_mb=None, cpu="50m"):
    return {"requests": {"cpu": cpu, "memory": f"{request_mb}Mi"}, "limits": {"memory": f"{limit_mb or request_mb}Mi"}}


def workload(name, reclaim, malloc_conf="", live_mb=64, max_mb=MAX_MB, labels=None, image="reclaim/burstd:dev", container=None):
    """A Deployment and Service for one server, with Reclaim attached if asked."""
    labels = {"app": name, "bench": "server", **(labels or {})}
    main = {"name": "app", "image": image, "imagePullPolicy": "IfNotPresent",
            "env": [{"name": "BURSTD_LIVE_MB", "value": str(live_mb)}, {"name": "MALLOC_CONF", "value": malloc_conf}],
            "readinessProbe": {"tcpSocket": {"port": 8080}, "periodSeconds": 2}, "resources": resources(max_mb), **(container or {})}
    spec = {"terminationGracePeriodSeconds": 0, "enableServiceLinks": False,
            "securityContext": {"runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532}, "containers": [main]}
    if reclaim:
        shared, library = {"name": "reclaim", "mountPath": "/run/reclaim"}, {"name": "reclaim-lib", "mountPath": "/opt/reclaim"}
        agent = {"image": "reclaim/agentd:dev", "imagePullPolicy": "IfNotPresent", "resources": resources(SIDECAR_MB, SIDECAR_LIMIT_MB, cpu="10m")}
        spec["initContainers"] = [
            {**agent, "name": "reclaim-install", "args": ["install", "/opt/reclaim"], "volumeMounts": [library]},
            {**agent, "name": "reclaim-agent", "restartPolicy": "Always", "env": [{"name": "RECLAIM_TLS_DIR", "value": "/tls"}],
             "volumeMounts": [shared, {"name": "tls", "mountPath": "/tls"}]}]
        spec["volumes"] = [{"name": "reclaim", "emptyDir": {}}, {"name": "reclaim-lib", "emptyDir": {}}, {"name": "tls", "secret": {"secretName": "reclaim-agent-tls"}}]
        main["env"] = main["env"] + [{"name": "LD_PRELOAD", "value": "/opt/reclaim/libreclaim.so"}]
        main["volumeMounts"] = [shared, {**library, "readOnly": True}]
    return [{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": name},
             "spec": {"replicas": 1, "selector": {"matchLabels": {"app": name}}, "template": {"metadata": {"labels": labels}, "spec": spec}}},
            {"apiVersion": "v1", "kind": "Service", "metadata": {"name": name}, "spec": {"selector": {"app": name}, "ports": [{"port": 8080}]}}]


def policy(name, mode, labels=None, **spec):
    return {"apiVersion": "reclaim.dev/v1alpha1", "kind": "ReclaimPolicy", "metadata": {"name": name},
            "spec": {**POLICY, "selector": {"matchLabels": labels or {"app": name}}, "containerName": "app", "mode": mode, **spec}}


def loadgen(name, args, cpu=None):
    """A pod that sends traffic to the Service `name` and prints a JSON summary."""
    return {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": f"{name}-load", "labels": {"bench": "load"}},
            "spec": {"restartPolicy": "Never", "enableServiceLinks": False, "terminationGracePeriodSeconds": 0, "containers": [{
                "name": "loadgen", "image": "reclaim/loadgen:dev", "imagePullPolicy": "IfNotPresent",
                "args": [f"-url=http://{name}:8080", *args], "resources": {"requests": {"cpu": cpu or "20m", "memory": "32Mi"}}}]}}


def pull(*images):
    """Pulls public images straight into the node: `kind load` cannot load multi-platform ones."""
    for image in images:
        sh("docker", "exec", "reclaim-control-plane", "crictl", "pull", image)


def wait_ready(selector="bench=server", timeout=120):
    kubectl("-n", NS, "wait", "--for=condition=Ready", "pod", "-l", selector, f"--timeout={timeout}s")


def mib(quantity):
    if not quantity:
        return 0.0
    units = {"Ki": 1 / 1024, "Mi": 1, "Gi": 1024}
    return float(quantity[:-2]) * units[quantity[-2:]] if quantity[-2:] in units else float(quantity) / MIB


def reserved(pod, container="app"):
    """MiB the scheduler counts for the pod: the largest of the requested, allocated and applied
    request of the main container, plus the sidecar's request."""
    spec = next(c for c in pod["spec"]["containers"] if c["name"] == container)
    status = next((c for c in pod["status"].get("containerStatuses", []) if c["name"] == container), {})
    side = sum(mib(c["resources"]["requests"]["memory"]) for c in pod["spec"].get("initContainers", []) if c.get("restartPolicy") == "Always")
    return side + max(mib(spec["resources"]["requests"].get("memory")), mib((status.get("allocatedResources") or {}).get("memory")),
                      mib(((status.get("resources") or {}).get("requests") or {}).get("memory")))


class Sampler(threading.Thread):
    """Records the reserved memory, restarts and identity of every server pod, about once a second."""

    def __init__(self, period=1.0):
        super().__init__(daemon=True)
        self.period, self.stopped, self.series, self.start_at = period, threading.Event(), {}, time.monotonic()
        self.wall = time.time() - self.start_at  # wall-clock time minus monotonic time
        self.oom = {}  # name -> OOM kills seen

    def run(self):
        while not self.stopped.wait(self.period):
            try:
                pods = http("GET", f"{PODS}?labelSelector=bench%3Dserver")[1]["items"]
            except (OSError, TypeError):
                continue
            now = round(time.monotonic() - self.start_at, 2)
            for p in pods:
                if p["metadata"].get("deletionTimestamp") or p["status"].get("phase") != "Running":
                    continue
                restarts = sum(c["restartCount"] for c in p["status"].get("containerStatuses", []))
                # The cgroup's own counter restarts with the container, so read the reason from the status.
                for c in p["status"].get("containerStatuses", []):
                    # Kubernetes sometimes misses an OOM kill and reports only SIGKILL. Nothing else here kills servers.
                    ended = c.get("lastState", {}).get("terminated") or {}
                    if ended.get("reason") == "OOMKilled" or ended.get("exitCode") == 137:
                        self.oom.setdefault(p["metadata"]["labels"]["app"], set()).add((p["metadata"]["name"], c["name"], c["restartCount"]))
                self.series.setdefault(p["metadata"]["labels"]["app"], []).append((now, reserved(p), restarts, p["metadata"]["name"]))

    def finish(self):
        self.stopped.set()
        self.join()
        return self.series


def load_started(name):
    """Wall-clock time at which the load generator started, to the second."""
    at = kubectl("-n", NS, "get", "pod", f"{name}-load", "-o", "jsonpath={.status.containerStatuses[0].state.terminated.startedAt}")
    return calendar.timegm(time.strptime(at, "%Y-%m-%dT%H:%M:%SZ"))


def shortfall(used, series, offset, side):
    """How often, and by how many MiB on average over the run, the app used more than its request.
    `used` is [(s, MiB)], `offset` what to add to its times to get those of `series`. Good to about a second."""
    gaps = []
    for at, mib_used, *_ in used:
        request = next((s[1] for s in reversed(series) if s[0] <= at + offset), series[0][1]) - side
        gaps.append(max(0.0, mib_used - request))
    return {"share": sum(g > 0 for g in gaps) / len(gaps), "mean_mib": sum(gaps) / len(gaps)}


def average(series, column=1):
    """Time-weighted mean of a step function sampled at (t, value, ...)."""
    total = sum((b[0] - a[0]) * a[column] for a, b in zip(series, series[1:]))
    return total / (series[-1][0] - series[0][0])


def pod_of(name):
    return kubectl("-n", NS, "get", "pod", "-l", f"app={name}", "-o", "jsonpath={.items[0].metadata.name}")


def cgroup(pod, container="app"):
    """CPU seconds, memory now and memory events of a container since it started, and the CPU seconds of
    libreclaim's thread in it. Read from the node: `kubectl exec` would start a process inside the
    container and charge it about 4 ms of CPU."""
    status = json.loads(kubectl("-n", NS, "get", "pod", pod, "-o", "json"))["status"]
    cid = next(c["containerID"] for c in status["containerStatuses"] + status.get("initContainerStatuses", []) if c["name"] == container)
    out = sh("docker", "exec", "reclaim-control-plane", "sh", "-c", 'cd "$(find /sys/fs/cgroup/kubelet.slice -type d -name "*$0*" | head -1)" && '
             'cat cpu.stat memory.stat memory.events && echo current $(cat memory.current); for p in $(cat cgroup.procs); do for t in /proc/$p/task/*; do '
             'if [ "$(cat $t/comm 2>/dev/null)" = libreclaim ]; then echo library $(cut -d" " -f1 $t/schedstat); fi; done; done', cid.split("//")[1])
    v = {m[1]: int(m[2]) for m in re.finditer(r"^(\w+) (\d+)$", out, re.M)}
    return {"cpu_s": v["usage_usec"] / 1e6, "minor_faults": v["pgfault"] - v["pgmajfault"], "major_faults": v["pgmajfault"], "oom_kills": v["oom_kill"], "memory": v["current"],
            "library_cpu_s": v.get("library", 0) / 1e9}


def outside_cores():
    """CPU cores that programs outside the container VM are using, or None on Linux, where there is no VM."""
    if sys.platform != "darwin":
        return None
    return sum(float(line.split(None, 1)[0]) for line in sh("ps", "-Ao", "pcpu=,comm=").splitlines() if "VirtualMachine" not in line) / 100


def operator_metrics():
    """Every metric of the operator, as {(name, frozenset(labels)): value}."""
    pods = http("GET", f"{API}/api/v1/namespaces/reclaim-system/pods?labelSelector=app.kubernetes.io%2Fname%3Dreclaim")[1]["items"]
    name = next(p["metadata"]["name"] for p in pods if not p["metadata"].get("deletionTimestamp"))
    text = http("GET", f"{API}/api/v1/namespaces/reclaim-system/pods/{name}:8080/proxy/metrics")[1]
    out = {}
    for m in re.finditer(r"^(\w+)(?:\{(.*)\})? (\S+)$", text, re.M):
        out[m[1], frozenset(re.findall(r'(\w+)="([^"]*)"', m[2] or ""))] = float(m[3])
    return out


def total(metrics, name, **labels):
    want = {(k, v) for k, v in labels.items()}
    return sum(v for (n, l), v in metrics.items() if n == name and want <= l)


def quantile(before, after, name, q, **labels):
    """Quantile of a histogram's growth between two readings, by linear interpolation as in Prometheus."""
    # Linux derives this time from the clock, so a clock correction moves it a little without a restart.
    if total(after, "process_start_time_seconds") - total(before, "process_start_time_seconds") > 5:
        raise RuntimeError("the operator restarted during the run, so its counters started again")
    bounds = {}
    for (n, l), v in after.items():
        if n == name + "_bucket" and {(k, x) for k, x in labels.items()} <= l:
            le = float(dict(l)["le"])
            bounds[le] = bounds.get(le, 0) + v - before.get((n, l), 0)
    last_le, last = 0.0, 0.0
    count = bounds.get(float("inf"), 0)
    if not count:
        return None
    for le in sorted(bounds):
        if bounds[le] >= q * count:
            return last_le if le == float("inf") else last_le + (le - last_le) * (q * count - last) / (bounds[le] - last)
        last_le, last = le, bounds[le]
    return last_le


def load_result(name, timeout):
    """Waits for the load generator and returns its summary."""
    end = time.time() + timeout
    while time.time() < end:
        phase = kubectl("-n", NS, "get", "pod", f"{name}-load", "-o", "jsonpath={.status.phase}")
        if phase in ("Succeeded", "Failed"):
            out = kubectl("-n", NS, "logs", f"{name}-load")
            if phase == "Failed":
                raise RuntimeError(f"{name}: load generator failed: {out[-500:]}")
            return json.loads(out)
        time.sleep(1)
    raise RuntimeError(f"{name}: load generator did not finish")


def operator_overhead(before, after, seconds):
    return {"cpu_cores": (total(after, "process_cpu_seconds_total") - total(before, "process_cpu_seconds_total")) / seconds,
            "memory_mib": total(after, "process_resident_memory_bytes") / MIB}
