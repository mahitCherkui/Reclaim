#!/usr/bin/env python3
"""Experiment 2: purge-before-shrink against tuned jemalloc.

Five allocator configurations serve identical traffic: 100 /work requests per
second plus bursts. Two patterns, fixed before the first run:
  sparse  one 400 MiB burst every 15 s. Purge-on-demand purges after every burst,
          so it does as much purging as a tuned allocator. Its worst case.
  train   a burst every 2 s for 30 s, then 30 s quiet. Purge-on-demand purges once,
          when the service has gone quiet, as the operator would.
Each run gets dedicated CPUs: two for burstd, one for loadgen. Several lanes run
at once, and configurations rotate between lanes so none always gets the same one.
"""
import argparse
import concurrent.futures as cf
import json
import os
import subprocess

from common import ROOT, environment, save, sh

IMAGE = "reclaim/burstd:dev"
LIVE_MB, BURST_MB, DURATION_S, PURGE_DELAY = 64, 400, 60, "3s"
CONFIGS = {
    "default": ("", False),
    "tuned-0ms": ("background_thread:true,dirty_decay_ms:0", False),
    "tuned-1000ms": ("background_thread:true,dirty_decay_ms:1000", False),
    "tuned-5000ms": ("background_thread:true,dirty_decay_ms:5000", False),
    "purge-on-demand": ("", True),
}
PATTERNS = ("sparse", "train")
CPUS_PER_LANE = 3


def build_loadgen():
    arch = sh("docker", "version", "--format", "{{.Server.Arch}}")
    subprocess.run(["go", "build", "-o", ROOT / "bin" / "loadgen-linux", "."], check=True,
                   cwd=ROOT / "loadgen",
                   env={**os.environ, "CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": arch})


def run(lane, config, pattern, rep):
    malloc_conf, purge = CONFIGS[config]
    name = f"exp2-lane{lane}"
    first = lane * CPUS_PER_LANE
    sh("docker", "rm", "-f", name, check=False)
    sh("docker", "run", "-d", "--name", name, "--cpuset-cpus", f"{first},{first + 1}",
       "-m", "1g", "--memory-swap", "1g", "-e", f"MALLOC_CONF={malloc_conf}",
       "-e", f"BURSTD_LIVE_MB={LIVE_MB}", IMAGE)
    try:
        out = sh("docker", "run", "--rm", "--network", f"container:{name}",
                 "--cpuset-cpus", first + 2, "-v", f"{ROOT / 'bin'}:/bin/lg:ro",
                 "--entrypoint", "/bin/lg/loadgen-linux", IMAGE,
                 "-pattern", pattern, "-duration", f"{DURATION_S}s", "-burst-mb", BURST_MB,
                 *(["-purge-delay", PURGE_DELAY] if purge else []))
    finally:
        sh("docker", "rm", "-f", name, check=False)
    print(f"  {pattern:7} {config:16} rep {rep} lane {lane}", flush=True)
    return dict(config=config, pattern=pattern, rep=rep, lane=lane, result=json.loads(out))


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--reps", type=int, default=6)
    ap.add_argument("--lanes", type=int, default=3)
    args = ap.parse_args()
    env = environment()
    build_loadgen()
    combos = [(c, p) for p in PATTERNS for c in CONFIGS]
    lanes = [[] for _ in range(args.lanes)]
    for rep in range(args.reps):
        for i, (c, p) in enumerate(combos):
            lanes[(i + rep) % args.lanes].append((c, p, rep))
    with cf.ThreadPoolExecutor(args.lanes) as pool:
        parts = pool.map(lambda n: [run(n, *job) for job in lanes[n]], range(args.lanes))
        runs = [r for part in parts for r in part]
    save("exp2.json", {
        "environment": env,
        "parameters": dict(live_mb=LIVE_MB, burst_mb=BURST_MB, duration_s=DURATION_S,
                           purge_delay=PURGE_DELAY, reps=args.reps, lanes=args.lanes,
                           cpus="2 burstd + 1 loadgen per lane", configs=CONFIGS),
        "runs": runs,
    })


if __name__ == "__main__":
    main()
