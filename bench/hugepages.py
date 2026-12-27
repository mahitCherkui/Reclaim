#!/usr/bin/env python3
"""Does purged memory stay away with transparent hugepages?

Runs the test server in one container without Kubernetes, with the kernel's default for this machine and with
jemalloc asking for hugepages everywhere (thp:always), which is what a node with the setting "always" gives
every program. After a burst and a purge the service rests, and the kernel may fill holes with whole hugepages again.
"""
import argparse
import json
import subprocess

from lib import ROOT, environment, save, say

INSIDE = r"""
import json, os, socket, struct, subprocess, sys, tempfile, time, urllib.request
rest, runs, port, live = int(sys.argv[1]), [], 18080, 64
def ask(r, kind):
    with socket.socket(socket.AF_UNIX) as s:
        s.settimeout(9); s.connect(f"{r['dir']}/{r['p'].pid}.sock"); s.sendall(b"RCLM" + struct.pack("<BBHI", 1, kind, 0, 0))
        head = s.recv(12, socket.MSG_WAITALL); s.recv(struct.unpack("<I", head[8:])[0], socket.MSG_WAITALL)
        return head[5] == 0x80 + kind
def look(r):
    v = {l.split()[0]: int(l.split()[1]) / 1024 for l in open(f"/proc/{r['p'].pid}/smaps_rollup") if l.startswith(("Rss:", "AnonHugePages:"))}
    return {"resident_mib": round(v["Rss:"], 1), "huge_mib": round(v["AnonHugePages:"], 1)}
for i in range(3):
    for conf in ("", "thp:always"):
        port += 1; d = tempfile.mkdtemp()
        env = {**os.environ, "LD_PRELOAD": "/usr/local/lib/libreclaim.so", "RECLAIM_SOCKET_DIR": d, "MALLOC_CONF": conf, "BURSTD_LIVE_MB": str(live), "BURSTD_LISTEN_PORT": str(port)}
        runs.append(dict(conf=conf or "default", port=port, dir=d, p=subprocess.Popen(["/bench/burstd"], env=env, stdout=subprocess.DEVNULL)))
time.sleep(3)
for r in runs:
    for _ in range(3):
        urllib.request.urlopen(urllib.request.Request(f"http://127.0.0.1:{r['port']}/burst?mb=300&hold_ms=100", method="POST")).read()
    r["burst"] = look(r); assert ask(r, 3), "the purge failed"; r["purged"] = look(r); r["resting"] = []
start = time.monotonic()
while time.monotonic() - start < rest:
    time.sleep(15)
    for r in runs: r["resting"].append({"after_s": round(time.monotonic() - start), **look(r)})
for r in runs:
    r["purged_again"] = None if not ask(r, 3) else look(r)
    r.pop("p").kill(); r.pop("dir"); r.pop("port")
print(json.dumps({"setting": open("/sys/kernel/mm/transparent_hugepage/enabled").read().strip(), "runs": runs}))
"""


def image():
    """The test server with the library, and Python. The sidecar's image has the library, the server's image the server."""
    name = "reclaim-bench-hugepages"
    subprocess.run(["docker", "build", "-q", "-t", name, "-"], check=True, text=True, stdout=subprocess.DEVNULL, input=(
        "FROM reclaim-dev:latest\nCOPY --from=reclaim/burstd:dev /usr/local/bin/burstd /bench/burstd\n"
        "COPY --from=reclaim/agentd:dev /usr/local/lib/libreclaim.so /usr/local/lib/libreclaim.so\n"))
    return name


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--rest", type=int, default=300, help="seconds to rest after the purge")
    p.add_argument("--out", default="bench-hugepages.json")
    a = p.parse_args()
    env = environment()
    out = subprocess.run(["docker", "run", "--rm", "-i", image(), "python3", "-", str(a.rest)], check=True, text=True, capture_output=True, input=INSIDE).stdout
    data = json.loads(out.splitlines()[-1])
    summary = {}
    for conf in ("default", "thp:always"):
        runs = [r for r in data["runs"] if r["conf"] == conf]
        summary[conf] = {k: sorted(get(r) for r in runs)[len(runs) // 2] for k, get in (
            ("burst_mib", lambda r: r["burst"]["resident_mib"]), ("purged_mib", lambda r: r["purged"]["resident_mib"]),
            ("rested_mib", lambda r: r["resting"][-1]["resident_mib"]), ("rested_huge_mib", lambda r: r["resting"][-1]["huge_mib"]),
            ("purged_again_mib", lambda r: r["purged_again"]["resident_mib"]))}
        say({conf: summary[conf]})
    save(a.out, {"environment": env, "parameters": {"rest_s": a.rest, "live_mib": 64, "burst_mib": 300}, "summary": summary, **data})


if __name__ == "__main__":
    main()
