#!/usr/bin/env python3
"""Agent overhead: what one reading costs, and how purge time grows with the amount purged.

Runs without Kubernetes: a server with libreclaim preloaded and an agent share one container.
Agent traffic is unencrypted here. The CPU share of the sidecar under mutual TLS is in latency.py.
"""
import re
import sys

from lib import MIB, RESULTS, ROOT, environment, http, med, save, say, sh, spread

NAME, PORT, AGENT_PORT = "reclaim-overhead", 18931, 18932
SIZES, REPS, READS = (64, 256, 1024, 2048), 5, 3000


# About ten times what a laptop needs: shared CI machines are slow, and this should only catch real regressions.
MAX_READ_P99_US, MAX_PURGE_MS_PER_GIB, MIN_FREED = 5000, 400, 0.85


def check(reads, purges):
    """Fails if a reading or a purge became much slower, or a purge stopped freeing memory."""
    big = [p for p in purges if p["burst_mb"] == 1024]
    ms, freed = med([p["ms"] for p in big]), med([p["freed_mib"] for p in big]) / 1024
    say(f"limits: read p99 {reads['p99']:.0f} of {MAX_READ_P99_US} us, purge of 1 GiB {ms:.0f} of {MAX_PURGE_MS_PER_GIB} ms, freed {freed:.0%} of at least {MIN_FREED:.0%}")
    if reads["p99"] > MAX_READ_P99_US or ms > MAX_PURGE_MS_PER_GIB or freed < MIN_FREED:
        sys.exit("performance regression")


def main():
    env = environment()
    sh("env", "GOOS=linux", "CGO_ENABLED=0", "go", "build", "-C", ROOT / "operator", "-o", ROOT / "bin/reclaimctl-linux", "./cmd/reclaimctl")
    sh("docker", "rm", "-f", NAME, check=False)
    # The agent image has the library and the agent. The server comes from its own image.
    sh("docker", "create", "--name", NAME, "--memory", "4g", "--user", "65532", "-e", "RECLAIM_SOCKET_DIR=/tmp", "-e", "RECLAIM_INSECURE=1",
       "-e", "RECLAIM_MIN_PURGE_INTERVAL_MS=0", "-v", f"{ROOT / 'bin'}:/x:ro", "-p", f"127.0.0.1:{PORT}:8080", "-p", f"127.0.0.1:{AGENT_PORT}:9443",
       "--entrypoint", "sleep", "reclaim/bench-overhead:dev", "infinity")
    try:
        sh("docker", "start", NAME)
        sh("docker", "exec", "-d", "-e", "LD_PRELOAD=/usr/local/lib/libreclaim.so", NAME, "burstd")
        sh("docker", "exec", "-d", NAME, "reclaim-agentd", "serve")
        ctl = lambda *a: sh("docker", "exec", NAME, "/x/reclaimctl-linux", *a)
        for _ in range(100):
            try:
                ctl("stats")
                break
            except RuntimeError:
                continue
        reads = {k: float(v) for k, v in re.findall(r"(p\d+) (\d+)", ctl("bench", str(READS)))}
        say(f"GetStats latency, us: {reads}")
        purges = []
        for mb in SIZES:
            for _ in range(REPS):
                assert http("POST", f"http://127.0.0.1:{PORT}/burst?mb={mb}&hold_ms=50", timeout=60)[0] == 200
                freed, took, unit = re.search(r"freed ([\d.]+) MiB in ([\d.]+)(µs|ms|s)", ctl("purge")).groups()
                purges.append(dict(burst_mb=mb, freed_mib=float(freed), ms=float(took) * {"µs": 1e-3, "ms": 1, "s": 1e3}[unit]))
            say(f"{mb} MiB: {spread([p['ms'] for p in purges if p['burst_mb'] == mb])} ms, freed {med([p['freed_mib'] for p in purges if p['burst_mb'] == mb]):.0f} MiB")
        libs = {n: int(sh("docker", "exec", NAME, "stat", "-Lc", "%s", p)) for n, p in
                (("libreclaim.so", "/usr/local/lib/libreclaim.so"), ("reclaim-agentd", "/usr/local/bin/reclaim-agentd"))}
    finally:
        sh("docker", "rm", "-f", NAME, check=False)
    if "--check" in sys.argv:
        return check(reads, purges)
    save("bench-overhead.json", {"environment": env, "parameters": {"reads": READS, "reps": REPS}, "get_stats_us": reads, "purges": purges, "bytes": libs})


if __name__ == "__main__":
    main()
