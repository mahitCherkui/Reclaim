#!/usr/bin/env python3
"""End-to-end test against real pods in the kind cluster. Needs `make install` first.

Runs in its own namespace and deletes it afterwards. Every check looks at the real pod
or the real cgroup, not only at what the operator reports.
"""
import json
import pathlib
import subprocess
import sys
import threading
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[2] / "experiments"))
from common import CONTEXT, MIB, ROOT, http, kubectl, sh  # noqa: E402

NS, PORT = "reclaim-e2e", 18910
PODS = f"http://127.0.0.1:{PORT}/api/v1/namespaces/{NS}/pods"
START = time.time()


def say(text):
    print(f"[{time.time() - START:5.1f}s] {text}", flush=True)


def until(what, check, timeout=60):
    end = time.time() + timeout
    while time.time() < end:
        value = check()
        if value:
            say(f"ok: {what}")
            return value
        time.sleep(0.3)
    raise AssertionError(f"timed out: {what}\n{kubectl('-n', NS, 'get', 'rp', '-o', 'yaml', check=False)[-2500:]}")


def pod():
    items = json.loads(kubectl("-n", NS, "get", "pods", "-l", "app=burstd", "-o", "json"))["items"]
    return next(p for p in items if not p["metadata"].get("deletionTimestamp"))


def applied(p):
    """Request and limit the kubelet has applied, in MiB."""
    r = next(c for c in p["status"]["containerStatuses"] if c["name"] == "burstd")["resources"]
    unit = {"Mi": 1, "Gi": 1024}
    q = lambda v: int(float(v[:-2]) * unit[v[-2:]])
    return q(r["requests"]["memory"]), q(r["limits"]["memory"])


def burstd(method, path):
    return http(method, f"{PODS}/{pod()['metadata']['name']}:8080/proxy{path}")


def restarts():
    return sum(c["restartCount"] for c in pod()["status"]["containerStatuses"])


def policy(mode, limit_policy="Fixed", **more):
    spec = {"selector": {"matchLabels": {"app": "burstd"}}, "containerName": "burstd", "mode": mode,
            "limitPolicy": limit_policy, "minMemory": "128Mi", "maxMemory": "768Mi", "window": "8s",
            "cooldown": "5s", "resizeTimeout": "20s", "agentTimeout": "15s", **more}
    kubectl("-n", NS, "apply", "-f", "-", input=json.dumps({
        "apiVersion": "reclaim.dev/v1alpha1", "kind": "ReclaimPolicy", "metadata": {"name": "burstd"}, "spec": spec}))


def state():
    pods = json.loads(kubectl("-n", NS, "get", "rp", "burstd", "-o", "json")).get("status", {}).get("pods", [])
    return pods[0] if pods else {}


def in_flight(what, timeout=60):
    """Returns while a cycle is under way. It can be over in a fraction of a second, so this follows every change of the status."""
    p = subprocess.Popen(["kubectl", "--context", CONTEXT, "-n", NS, "get", "rp", "burstd", "-w", "-o", "jsonpath={.status.pods[0].phase}{\"\\n\"}"], stdout=subprocess.PIPE, text=True)
    late = threading.Timer(timeout, p.kill)
    late.start()
    try:
        if not any(line.strip() in ("Purging", "Verifying", "Resizing") for line in p.stdout):
            raise AssertionError(f"timed out: {what}")
        say(f"ok: {what}")
    finally:
        late.cancel()
        p.kill()
        p.wait()


def ctl(secret, *args):
    """Runs reclaimctl in the cluster with the certificate from `secret`."""
    ns = NS if secret == "reclaim-agent-tls" else "reclaim-system"
    name = "ctl-" + secret.split("-")[1]
    body = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name}, "spec": {
        "restartPolicy": "Never", "securityContext": {"runAsUser": 65532}, "containers": [{
            "name": name, "image": "reclaim/operator:dev", "imagePullPolicy": "Never", "command": ["/reclaimctl"],
            "args": ["-addr", f"{pod()['status']['podIP']}:9443", "-tls-dir", "/tls", *args],
            "volumeMounts": [{"name": "tls", "mountPath": "/tls"}]}],
        "volumes": [{"name": "tls", "secret": {"secretName": secret}}]}}
    kubectl("-n", ns, "delete", "pod", name, "--ignore-not-found", "--wait")
    kubectl("-n", ns, "apply", "-f", "-", input=json.dumps(body))
    until(f"{name} finished", lambda: kubectl("-n", ns, "get", "pod", name, "-o", "jsonpath={.status.phase}") in ("Succeeded", "Failed"), 30)
    out = kubectl("-n", ns, "logs", name)
    kubectl("-n", ns, "delete", "pod", name, "--wait=false")
    return out


def injected_pods_work():
    """reclaimctl inject on plain manifests, for each way of sharing the socket. The operator must reach
    the library in all of them, which a look at the YAML cannot show."""
    users = {"unknown": {}, "user": {"runAsUser": 1000}, "root": {"runAsUser": 0}, "group": {"runAsUser": 1000, "fsGroup": 2000}}
    plain = [{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": f"plain-{name}", "labels": {"app": "plain"}}, "spec": {
        "terminationGracePeriodSeconds": 0, "securityContext": security, "containers": [{
            "name": "app", "image": "reclaim/burstd:dev", "imagePullPolicy": "Never", "resources": {"requests": {"memory": "256Mi"}, "limits": {"memory": "256Mi"}}}]}}
        for name, security in users.items()]
    out = sh("go", "-C", ROOT / "operator", "run", "./cmd/reclaimctl", "inject", "-image", "reclaim/agentd:dev",
             input=json.dumps({"apiVersion": "v1", "kind": "List", "items": plain}))
    kubectl("-n", NS, "apply", "-f", "-", input=out)
    kubectl("-n", NS, "apply", "-f", "-", input=json.dumps({"apiVersion": "reclaim.dev/v1alpha1", "kind": "ReclaimPolicy", "metadata": {"name": "plain"}, "spec": {
        "selector": {"matchLabels": {"app": "plain"}}, "containerName": "app", "minMemory": "64Mi", "maxMemory": "256Mi", "window": "5s"}}))

    def measured():
        pods = json.loads(kubectl("-n", NS, "get", "rp", "plain", "-o", "json")).get("status", {}).get("pods", [])
        return len([p for p in pods if p.get("target") and not p.get("message")]) == len(users)
    until("inject works for " + ", ".join(users), measured)
    kubectl("-n", NS, "delete", "rp", "plain", "--timeout=30s")
    kubectl("-n", NS, "delete", "pods", "-l", "app=plain", "--wait=false")


def bad_policy_is_rejected():
    for change, expect in (({"minMemory": "2Gi"}, "minMemory must not be greater"), ({"selector": {}}, "selector must not be empty"), ({"cooldown": "1s"}, "cooldown must be at least 5s"),
                           ({"window": "0s"}, "window"), ({"agentTimeout": "1s"}, "agentTimeout"), ({"resizeTimeout": "-1s"}, "resizeTimeout")):
        spec = {"selector": {"matchLabels": {"app": "x"}}, "containerName": "x", "minMemory": "1Mi", "maxMemory": "1Gi", **change}
        p = subprocess.run(["kubectl", "--context", CONTEXT, "-n", NS, "apply", "-f", "-"], capture_output=True, text=True,
                           input=json.dumps({"apiVersion": "reclaim.dev/v1alpha1", "kind": "ReclaimPolicy", "metadata": {"name": "bad"}, "spec": spec}))
        assert p.returncode != 0 and expect in p.stderr, p
    say("ok: the API server rejects invalid policies")


def main():
    kubectl("create", "namespace", NS)
    sh(ROOT / "bin" / "helm", "--kube-context", CONTEXT, "upgrade", "reclaim", ROOT / "deploy/helm/reclaim", "-n", "reclaim-system",
       "--reuse-values", "--set", f"agentTLS.agentNamespaces={{default,{NS}}}", "--wait")
    proxy = subprocess.Popen(["kubectl", "--context", CONTEXT, "proxy", f"--port={PORT}"], stdout=subprocess.DEVNULL)
    try:
        kubectl("-n", NS, "apply", "-f", ROOT / "deploy/examples/burstd.yaml")
        kubectl("-n", NS, "rollout", "status", "deploy/burstd", "--timeout=60s")
        bad_policy_is_rejected()
        injected_pods_work()
        first = pod()["metadata"]["uid"]

        policy("Observe")
        burstd("POST", "/burst?mb=400&hold_ms=500")
        until("Observe proposes a target", lambda: state().get("target"))
        time.sleep(5)
        assert applied(pod()) == (768, 768), applied(pod())
        assert burstd("GET", "/stats")[1]["dirty"] > 300 * MIB, "Observe must not purge"
        say("ok: Observe changed nothing")

        policy("Enforce")
        until("shrinks after the burst", lambda: applied(pod())[0] < 250)
        assert burstd("GET", "/stats")[1]["cgroup_current"] < 150 * MIB, "usage should really have fallen"
        burstd("POST", "/burst?mb=300&ramp_ms=3000&hold_ms=2000")
        until("grew for the next burst", lambda: applied(pod())[0] > 300, 10)
        until("shrinks again", lambda: applied(pod())[0] < 250)

        kubectl("-n", NS, "annotate", "pod", pod()["metadata"]["name"], "reclaim.dev/paused=true")
        until("the annotation pauses the pod", lambda: state().get("reason") == "Paused")
        burstd("POST", "/burst?mb=300&ramp_ms=2000&hold_ms=500")
        until("a paused pod still grows", lambda: applied(pod())[0] > 300, 10)
        until("the growth's cooldown is over", lambda: state().get("reason") == "Paused", 90)
        time.sleep(10)  # Longer than the window: without the pause it would shrink now.
        assert applied(pod())[0] > 300, "a paused pod must not shrink"

        policy("Enforce", cpuBudgetPercent=1)
        kubectl("-n", NS, "annotate", "pod", pod()["metadata"]["name"], "reclaim.dev/paused-")
        until("shrinks once resumed", lambda: applied(pod())[0] < 250)
        after = until("the CPU budget sets when the next shrink may come", lambda: state().get("shrinkAfter"))
        assert after > state()["shrunkAt"], (after, state())
        out = sh("go", "-C", ROOT / "operator", "run", "./cmd/reclaimctl", "-context", CONTEXT, "-n", NS, "status")
        assert "burstd" in out and "768Mi" in out and "saved" in out, out
        say("ok: reclaimctl status shows the saving")
        policy("Enforce", cpuBudgetPercent=0)

        say("killing the operator while it resizes")
        burstd("POST", "/burst?mb=300&ramp_ms=2000&hold_ms=500")
        in_flight("a resize is in flight")
        kubectl("-n", "reclaim-system", "delete", "pod", "-l", "app.kubernetes.io/name=reclaim", "--grace-period=0", "--force")
        assert burstd("GET", "/healthz")[0] == 200
        until("a new operator finishes the job", lambda: applied(pod())[0] < 250 and state().get("phase") in ("Cooldown", "Stable"), 90)

        policy("Enforce", "Follow")
        until("Follow lowers the limit too", lambda: applied(pod())[1] < 250, 60)
        assert burstd("GET", "/stats")[1]["cgroup_max"] == applied(pod())[1] * MIB, "the cgroup must agree"

        out = ctl("reclaim-agent-tls", "purge")
        assert "PermissionDenied" in out, out
        out = ctl("reclaim-operator-tls", "stats")
        assert "reclaimable" in out, out
        say("ok: the agent obeys the operator's certificate and refuses another agent's")

        kubectl("-n", NS, "delete", "rp", "burstd", "--timeout=60s")
        until("deleting the policy restores the pod", lambda: applied(pod()) == (768, 768), 30)
        assert pod()["metadata"]["uid"] == first and restarts() == 0, "the pod must be the same one, never restarted"
        say("PASS: same pod throughout, 0 restarts")
    finally:
        proxy.terminate()
        kubectl("-n", NS, "delete", "rp", "--all", "--timeout=30s", check=False)
        kubectl("delete", "namespace", NS, "--timeout=120s", check=False)  # Wait: the other test uses the same name


if __name__ == "__main__":
    main()
