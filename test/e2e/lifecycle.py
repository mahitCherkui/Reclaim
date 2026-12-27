#!/usr/bin/env python3
"""What happens around Reclaim's own life, in the kind cluster: uninstalling, an upgrade that forgot the CRD, a crashing sidecar.

Needs `make install`. It uninstalls the release in between and installs it again at the end.
"""
import copy
import json
import subprocess
import threading
import time

from e2e import CONTEXT, NS, PORT, ROOT, applied, burstd, kubectl, pod, policy, say, sh, state, until

CRD = ROOT / "deploy/helm/reclaim/crds/reclaim.dev_reclaimpolicies.yaml"
SYSTEM = "reclaim-system"


def helm(*args):
    return sh(ROOT / "bin/helm", "--kube-context", CONTEXT, *args)


def install(namespaces=f"default,{NS}"):  # The same values as `make install`, plus this namespace.
    helm("upgrade", "--install", "reclaim", ROOT / "deploy/helm/reclaim", "-n", SYSTEM, "--wait", "--timeout", "120s",
         "--set", f"syncPeriod=2s,replicas=1,maxNodeSavingsPercent=0,agentTLS.agentNamespaces={{{namespaces}}}")


def ready(p):
    return any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))


def policy_ready():
    conditions = json.loads(kubectl("-n", NS, "get", "rp", "burstd", "-o", "json")).get("status", {}).get("conditions", [])
    return next((c["reason"] for c in conditions if c["type"] == "Ready"), None)


def shrinks(what):
    burstd("POST", "/burst?mb=400&hold_ms=200")
    until(what, lambda: applied(pod())[0] < 250)


def sidecar_crashes(times=3):
    """The sidecar's container counts for the pod's readiness. If it ended with every crash, clients of the Service
    would lose a healthy service: for 1, 14 and 28 seconds in a run before the agent restarted itself."""
    address = kubectl("-n", NS, "get", "svc", "burstd", "-o", "jsonpath={.spec.clusterIP}")
    node = lambda command: subprocess.run(["docker", "exec", "reclaim-control-plane", "sh", "-c", command], capture_output=True, text=True)
    uid = pod()["metadata"]["uid"].replace("-", "_")
    agents = lambda: node(f"for p in $(pgrep -f reclaim-agentd); do grep -q '{uid}' /proc/$p/cgroup && echo $p; done").stdout.split()
    stop, failed, probes = threading.Event(), [], []

    def probe():
        while not stop.wait(0.1):
            probes.append(1)
            if node(f"curl -sf -m 2 -o /dev/null http://{address}:8080/work").returncode != 0:
                failed.append(1)
    thread = threading.Thread(target=probe)
    thread.start()
    for i in range(times):
        old = agents()[-1]
        node(f"kill -9 {old}")
        until(f"the agent runs again after crash {i + 1}", lambda: len(agents()) == 2 and agents()[-1] != old, 60)
    until("the operator reaches it again", lambda: not state().get("message"), 60)
    stop.set()
    thread.join()
    status = pod()["status"]
    assert all(s["restartCount"] == 0 for s in status["initContainerStatuses"] + status["containerStatuses"]), "no container may end"
    assert not failed, f"{len(failed)} of {len(probes)} requests to the Service failed"
    say(f"ok: {len(probes)} requests to the Service during {times} crashes, none failed")


def main():
    kubectl("create", "namespace", NS)
    install()
    proxy = subprocess.Popen(["kubectl", "--context", CONTEXT, "proxy", f"--port={PORT}"], stdout=subprocess.DEVNULL)
    try:
        kubectl("-n", NS, "apply", "-f", ROOT / "deploy/examples/burstd.yaml")
        kubectl("-n", NS, "rollout", "status", "deploy/burstd", "--timeout=60s")
        policy("Enforce")
        shrinks("shrinks")
        sidecar_crashes()

        say("uninstalling as the documentation says")
        kubectl("delete", "rp", "--all", "-A", "--timeout=90s")
        until("the pod has its size back", lambda: applied(pod()) == (768, 768), 30)
        helm("uninstall", "reclaim", "-n", SYSTEM, "--wait")
        old = pod()["metadata"]["name"]
        kubectl("-n", NS, "delete", "pod", old, "--wait")
        until("a new pod of an injected workload starts without Reclaim", lambda: ready(pod()), 60)

        say("installing the operator with a CRD that lacks a field")
        crd = json.loads(kubectl("get", "crd", "reclaimpolicies.reclaim.dev", "-o", "json"))
        old_crd = copy.deepcopy(crd)
        fields = old_crd["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["status"]["properties"]["pods"]["items"]["properties"]
        assert fields.pop("limitManaged", None), "the field under test is gone from the CRD"
        kubectl("replace", "-f", "-", input=json.dumps(old_crd))
        install()
        policy("Enforce", "Follow")
        until("the policy says that the CRD is outdated", lambda: policy_ready() == "CRDOutdated", 60)
        assert applied(pod()) == (768, 768), "nothing may shrink before the original size is safe"
        kubectl("apply", "--server-side", "--force-conflicts", "-f", CRD)
        until("it works once the CRD is applied", lambda: policy_ready() == "AllPodsManaged" and state().get("limitManaged"), 60)
        shrinks("the new certificates work for a sidecar that ran through the reinstallation")
        kubectl("-n", NS, "delete", "rp", "burstd", "--timeout=60s")
        say("PASS")
    finally:
        proxy.terminate()
        kubectl("delete", "namespace", NS, "--timeout=120s", check=False)  # Wait: the other test uses the same name
        kubectl("apply", "--server-side", "--force-conflicts", "-f", CRD)
        install("default")


if __name__ == "__main__":
    main()
