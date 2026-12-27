#!/usr/bin/env python3
"""What does a request feel while a purge runs?

p99 over a whole run cannot show this: shrinks are rare, and the few requests they touch vanish among the others.
Here one server without Kubernetes gets 1,000 requests a second. Every cycle has a burst, a pause, and then, in every
other cycle, a purge. Requests that overlap a purge are compared with those at the same point of a cycle without one.
"""
import argparse
import json
import subprocess

from lib import environment, outside_cores, save, say
from hugepages import image

INSIDE = r"""
import http.client, json, os, socket, struct, subprocess, sys, tempfile, threading, time
cycles, port, out = int(sys.argv[1]), 18080, []
now = time.monotonic
def purge(path):
    with socket.socket(socket.AF_UNIX) as s:
        s.settimeout(9); s.connect(path); s.sendall(b"RCLM" + struct.pack("<BBHI", 1, 3, 0, 0))
        head = s.recv(12, socket.MSG_WAITALL); s.recv(struct.unpack("<I", head[8:])[0], socket.MSG_WAITALL)
        assert head[5] == 0x83, "the purge failed"
for burst in (300, 1000):
    port += 1; d = tempfile.mkdtemp()
    env = {**os.environ, "LD_PRELOAD": "/usr/local/lib/libreclaim.so", "RECLAIM_SOCKET_DIR": d, "BURSTD_LIVE_MB": "64", "BURSTD_LISTEN_PORT": str(port)}
    p = subprocess.Popen(["/bench/burstd"], env=env, stdout=subprocess.DEVNULL)
    time.sleep(2)
    stop, seen, failed, start = threading.Event(), [], [], now()
    def client(i, clients=8, rate=1000):
        c, n = http.client.HTTPConnection("127.0.0.1", port), 0
        while not stop.is_set():
            due = start + (n * clients + i) / rate; n += 1
            time.sleep(max(0, due - now()))
            try:
                c.request("POST", "/work"); r = c.getresponse(); r.read(); assert r.status == 200
            except Exception as e:
                failed.append(str(e)); c.close(); continue
            seen.append((due, now()))  # From when it was due, so that waiting behind a stalled one counts.
    threads = [threading.Thread(target=client, args=(i,)) for i in range(8)]
    [t.start() for t in threads]
    windows, b = [], http.client.HTTPConnection("127.0.0.1", port)
    for n in range(cycles):
        b.request("POST", f"/burst?mb={burst}&hold_ms=50"); b.getresponse().read()
        time.sleep(0.3)
        t0 = now()
        if n % 2: purge(f"{d}/{p.pid}.sock")
        windows.append((n % 2, t0, now()))
        time.sleep(0.4)
    stop.set(); [t.join() for t in threads]; p.kill()
    out.append({"burst_mib": burst, "windows": [(w, a - start, b - start) for w, a, b in windows], "requests": [(a - start, b - start) for a, b in seen], "failed": failed})
print(json.dumps(out))
"""


def quantile(values, q):
    values = sorted(values)
    return values[min(len(values) - 1, int(q * len(values)))] if values else None


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--cycles", type=int, default=240, help="per burst size; half of them with a purge")
    p.add_argument("--out", default="bench-purge-latency.json")
    a = p.parse_args()
    env, outside = environment(), outside_cores()
    raw = subprocess.run(["docker", "run", "--rm", "-i", image(), "python3", "-", str(a.cycles)], check=True, text=True, stdout=subprocess.PIPE, input=INSIDE).stdout
    results = []
    for r in json.loads(raw.splitlines()[-1]):
        purges = [(t0, t1) for purged, t0, t1 in r["windows"] if purged]
        length = quantile([t1 - t0 for t0, t1 in purges], .5)
        # The same stretch of a cycle that has no purge.
        quiet = [(t0, t0 + length) for purged, t0, _ in r["windows"] if not purged]
        during = lambda windows: [1000 * (end - due) for due, end in r["requests"] if any(due < t1 and end > t0 for t0, t1 in windows)]  # noqa: B023,E731
        s = {"burst_mib": r["burst_mib"], "purges": len(purges), "purge_ms": {"p50": 1000 * length, "max": 1000 * max(t1 - t0 for t0, t1 in purges)}, "requests": len(r["requests"]), "failed": len(r["failed"])}
        for name, windows in (("purge", purges), ("no_purge", quiet)):
            ms = during(windows)
            s[name] = {"requests": len(ms), **{f"p{q}": round(quantile(ms, q / 100), 2) for q in (50, 90, 99)}, "max": round(max(ms), 2)}
        s["purge_ms"] = {k: round(v, 1) for k, v in s["purge_ms"].items()}
        say(s)
        results.append(s)
    save(a.out, {"environment": env, "parameters": {"rate": 1000, "cycles": a.cycles}, "outside_cores": outside, "results": results})


if __name__ == "__main__":
    main()
