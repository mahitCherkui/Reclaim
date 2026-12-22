#!/usr/bin/env python3
"""Comparison with the Vertical Pod Autoscaler, resizing in place (InPlaceOrRecreate).

VPA is built for daily patterns: it remembers peaks for days. That is a different goal, so it runs twice:
  vpa-default  as shipped (recommender every minute, 24 h aggregation and half-life)
  vpa-fast     the same code with its time constants cut to about a minute
The updater runs every 10 s for both, which favours vpa-default. Its admission controller is not
installed; it only affects new pods, and these pods are never replaced on purpose.

metrics-server is needed by VPA. It is built from source with `go install`.
"""
import argparse
import pathlib

from lib import *  # noqa: F403

VERSION, METRICS_SERVER = "1.7.0", "v0.9.2"
RAW = f"https://raw.githubusercontent.com/kubernetes/autoscaler/vertical-pod-autoscaler-{VERSION}/vertical-pod-autoscaler/deploy"
FAST = ["--recommender-name=fast", "--recommender-interval=10s", "--memory-aggregation-interval=1m", "--memory-aggregation-interval-count=2",
        "--memory-histogram-decay-half-life=30s", "--confidence-interval-memory=1m", "--pod-recommendation-min-memory-mb=128", "--leader-elect=false"]
ARMS = {"fixed": (None, ""), "enforce": ("Enforce", ""), "vpa-default": (None, ""), "vpa-fast": (None, ""), "vpa-fast-tuned": (None, TUNED)}
PATTERNS = {"idle": ["-pattern=idle", "-burst-mb=400", "-hold-ms=20000"], "periodic": ["-pattern=sparse", "-every=120s", "-burst-mb=400", "-hold-ms=20000"]}


def install():
    sh("env", "GOOS=linux", "CGO_ENABLED=0", "go", "install", f"sigs.k8s.io/metrics-server/cmd/metrics-server@{METRICS_SERVER}")
    binary = next(pathlib.Path(sh("go", "env", "GOPATH")).glob("bin/linux_*/metrics-server"))
    build = ROOT / ".tmp/metrics-server"
    build.mkdir(parents=True, exist_ok=True)
    (build / "metrics-server").write_bytes(binary.read_bytes())
    (build / "metrics-server").chmod(0o755)
    (build / "Dockerfile").write_text("FROM scratch\nCOPY metrics-server /metrics-server\nENTRYPOINT [\"/metrics-server\"]\n")
    sh("docker", "build", "-q", "-t", "reclaim/metrics-server:bench", build)
    pull(*[f"registry.k8s.io/autoscaling/vpa-{x}:{VERSION}" for x in ("recommender", "updater")])
    sh("kind", "load", "docker-image", "reclaim/metrics-server:bench", "--name", "reclaim")
    # Edited before it is applied, so that the node never pulls the upstream image.
    manifest = sh("curl", "-fsSL", f"https://github.com/kubernetes-sigs/metrics-server/releases/download/{METRICS_SERVER}/components.yaml")
    for old, new in ((f"registry.k8s.io/metrics-server/metrics-server:{METRICS_SERVER}", "reclaim/metrics-server:bench"),
                     ("- --metric-resolution=15s", "- --metric-resolution=10s\n        - --kubelet-request-timeout=5s\n        - --kubelet-insecure-tls")):
        assert manifest.count(old) == 1, old
        manifest = manifest.replace(old, new)
    (build / "components.yaml").write_text(manifest)
    kubectl("apply", "-f", build / "components.yaml")
    for f in ("vpa-v1-crd-gen", "vpa-rbac", "recommender-deployment", "updater-deployment"):
        kubectl("apply", "-f", f"{RAW}/{f}.yaml")
    small = {"requests": {"cpu": "20m", "memory": "64Mi"}, "limits": {"memory": "500Mi"}}
    fast = json.loads(kubectl("-n", "kube-system", "get", "deploy", "vpa-recommender", "-o", "json"))
    fast = {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "vpa-recommender-fast"}, "spec": {**fast["spec"]}}
    fast["spec"]["selector"] = {"matchLabels": {"app": "vpa-recommender-fast"}}
    fast["spec"]["template"]["metadata"]["labels"] = {"app": "vpa-recommender-fast"}
    fast["spec"]["template"]["spec"]["containers"][0].update(args=FAST, resources=small)
    apply(fast, ns="kube-system")
    for name, args in (("vpa-recommender", None), ("vpa-updater", ["--updater-interval=10s", "--use-admission-controller-status=false", "--min-replicas=1"])):
        ops = [{"op": "replace", "path": "/spec/template/spec/containers/0/resources", "value": small}]
        if args:
            ops.append({"op": "add", "path": "/spec/template/spec/containers/0/args", "value": args})
        kubectl("-n", "kube-system", "patch", "deploy", name, "--type=json", "-p", json.dumps(ops))
    for name in ("metrics-server", "vpa-recommender", "vpa-recommender-fast", "vpa-updater"):
        kubectl("-n", "kube-system", "rollout", "status", f"deploy/{name}", "--timeout=120s")


def uninstall():
    for f in ("updater-deployment", "recommender-deployment", "vpa-rbac", "vpa-v1-crd-gen"):
        kubectl("delete", "--ignore-not-found", "-f", f"{RAW}/{f}.yaml", check=False)
    kubectl("-n", "kube-system", "delete", "deploy", "vpa-recommender-fast", "--ignore-not-found")
    kubectl("delete", "--ignore-not-found", "-f", f"https://github.com/kubernetes-sigs/metrics-server/releases/download/{METRICS_SERVER}/components.yaml", check=False)


def vpa(name, recommender):
    spec = {"targetRef": {"apiVersion": "apps/v1", "kind": "Deployment", "name": name}, "updatePolicy": {"updateMode": "InPlaceOrRecreate", "minReplicas": 1},
            "resourcePolicy": {"containerPolicies": [{"containerName": "app", "minAllowed": {"memory": "128Mi"}, "maxAllowed": {"memory": f"{MAX_MB}Mi"},
                                                      "controlledResources": ["memory"], "controlledValues": "RequestsOnly"}]}}
    if recommender:
        spec["recommenders"] = [{"name": recommender}]
    return {"apiVersion": "autoscaling.k8s.io/v1", "kind": "VerticalPodAutoscaler", "metadata": {"name": name}, "spec": spec}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--reps", type=int, default=3)
    p.add_argument("--seconds", type=int, default=600)
    p.add_argument("--out", default="bench-vpa.json")
    a = p.parse_args()
    env, runs = environment(), []
    install()
    try:
        with Cluster():
            for rep in range(a.reps):
                names = {f"{arm}-{pat}": (arm, pat) for pat in PATTERNS for arm in ARMS}
                for name, (arm, _) in names.items():
                    mode, conf = ARMS[arm]
                    objects = workload(name, mode is not None, conf)
                    if mode:  # The same time scale as vpa-fast.
                        objects.append(policy(name, mode, window="1m", cooldown="30s"))
                    if arm.startswith("vpa"):
                        objects.append(vpa(name, "fast" if "fast" in arm else None))
                    apply(*objects)
                wait_ready()
                sampler = Sampler()
                sampler.start()
                apply(*[loadgen(n, [*PATTERNS[pat], "-rate=5", "-sample=2s", f"-duration={a.seconds}s"]) for n, (_, pat) in names.items()])
                loads = {n: load_result(n, a.seconds + 90) for n in names}
                series = sampler.finish()
                for n, (arm, pat) in names.items():
                    s = series[n]
                    used = [(x["at_ms"] / 1000, x["stats"]["cgroup_current"] / MIB) for x in loads[n]["samples"]]
                    runs.append(dict(arm=arm, pattern=pat, rep=rep, reserved_avg=average(s), used_avg=average(used), pods_seen=len({x[3] for x in s}), restarts=s[-1][2],
                                     oom_kills=len(sampler.oom.get(n, ())), errors=loads[n]["errors"], resizes=sum(x[1] != y[1] for x, y in zip(s, s[1:])),
                                     series=[(x[0], round(x[1])) for x in s]))
                    say(f"rep {rep + 1} {pat:9} {arm:15} reserved {runs[-1]['reserved_avg']:.0f} used {runs[-1]['used_avg']:.0f} resizes {runs[-1]['resizes']} pods {runs[-1]['pods_seen']}")
                save(a.out, {"environment": env, "parameters": {"vpa": VERSION, "metrics_server": METRICS_SERVER, "fast_flags": FAST, "seconds": a.seconds, "reps": a.reps}, "runs": runs})
                kubectl("-n", NS, "delete", "reclaimpolicies,vpa", "--all", "--timeout=60s")
                kubectl("-n", NS, "delete", "deploy,svc,pod", "--all", "--wait", "--timeout=90s")
    finally:
        uninstall()


if __name__ == "__main__":
    main()
