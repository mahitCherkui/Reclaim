"""Shared helpers for experiments. Standard library only."""
import hashlib
import json
import os
import pathlib
import platform
import statistics
import subprocess
import time
import urllib.error
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parent.parent
RESULTS = ROOT / "results"
MIB = 1024 * 1024
VERSIONS = dict(
    line.split("=", 1)
    for line in (ROOT / "versions.env").read_text().splitlines()
    if "=" in line and not line.startswith("#")
)
CONTEXT = "kind-" + VERSIONS["CLUSTER_NAME"]


def sh(*args, check=True, input=None):
    p = subprocess.run([str(a) for a in args], capture_output=True, text=True, input=input)
    if check and p.returncode != 0:
        raise RuntimeError(f"{' '.join(map(str, args))}\n{p.stderr.strip()}")
    return p.stdout.strip()


def kubectl(*args, **kw):
    return sh("kubectl", "--context", CONTEXT, *args, **kw)


def http(method, url, body=None, content_type="application/json", timeout=30):
    """Returns (status, parsed JSON or text)."""
    req = urllib.request.Request(url, method=method, data=body and json.dumps(body).encode())
    if body:
        req.add_header("Content-Type", content_type)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            status, raw = r.status, r.read()
    except urllib.error.HTTPError as e:
        status, raw = e.code, e.read()
    try:
        return status, json.loads(raw)
    except ValueError:
        return status, raw.decode(errors="replace")


def source_hash():
    """Identifies the code that was measured, also when it is not committed: a hash over every source file of the product
    and the load generator, by name and content. Documentation and the benchmarks themselves are left out."""
    parts = ["cpp", "operator", "loadgen", "proto", "deploy/docker", "deploy/helm"]
    files = sorted(set(sh("git", "-C", ROOT, "ls-files", "-co", "--exclude-standard", "--", *parts).splitlines()))
    total = hashlib.sha256()
    for name in files:
        if (ROOT / name).is_file():
            total.update(f"{name}\0{hashlib.sha256((ROOT / name).read_bytes()).hexdigest()}\n".encode())
    return total.hexdigest()


def environment():
    """Hardware and versions, saved next to every raw result."""
    info = json.loads(sh("docker", "info", "--format", "{{json .}}"))
    env = {
        "date": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
        "git_commit": sh("git", "-C", ROOT, "rev-parse", "HEAD"),
        "source_sha256": source_hash(),
        "git_dirty": bool(sh("git", "-C", ROOT, "status", "--porcelain", "--", ":!results")),
        "host": f"{platform.system()} {platform.machine()}",
        "vm_kernel": info["KernelVersion"],
        "vm_cpus": info["NCPU"],
        "vm_memory_bytes": info["MemTotal"],
        "cgroup_version": info["CgroupVersion"],
        "docker": info["ServerVersion"],
        "versions": VERSIONS,
    }
    if platform.system() == "Darwin":
        env["host_cpu"] = sh("sysctl", "-n", "machdep.cpu.brand_string")
    return env


def asleep_s():
    """Seconds this computer has spent asleep since it booted."""
    if platform.system() == "Darwin":
        return time.clock_gettime(time.CLOCK_MONOTONIC_RAW) - time.clock_gettime(time.CLOCK_UPTIME_RAW)
    return time.clock_gettime(time.CLOCK_BOOTTIME) - time.clock_gettime(time.CLOCK_MONOTONIC)


ASLEEP_AT_START = asleep_s()


def save(name, payload):
    """Writes a result, unless the computer slept since the script started: a pause of the whole
    cluster looks like slow requests and lost leases."""
    slept = asleep_s() - ASLEEP_AT_START
    if slept > 1:
        raise RuntimeError(f"{name} not written: the computer slept for {slept:.0f} s during the run")
    RESULTS.mkdir(exist_ok=True)
    path = RESULTS / name
    path.write_text(json.dumps(payload, separators=(",", ":")) + "\n")
    print(f"wrote {path.relative_to(ROOT)} ({os.path.getsize(path) // 1024} KiB)")


def med(values):
    return statistics.median(values) if values else float("nan")


def spread(values, fmt="{:.1f}"):
    """median [min-max]"""
    if not values:
        return "n/a"
    return f"{fmt.format(med(values))} [{fmt.format(min(values))}-{fmt.format(max(values))}]"
