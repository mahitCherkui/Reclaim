#!/usr/bin/env python3
"""Runs real binaries: burstd on real jemalloc with libreclaim.so preloaded, plus the sidecar."""
import json
import os
import pathlib
import socket
import struct
import subprocess
import sys
import tempfile
import time
import urllib.request

BURSTD, LIB, AGENTD = sys.argv[1:4]
MIB = 1 << 20
FIELDS = "current max anon inactive_file oom_kills psi10 psi_total allocated active resident dirty muzzy".split()


def ask(path, kind):
    with socket.socket(socket.AF_UNIX) as s:
        s.settimeout(5)
        s.connect(str(path))
        s.sendall(b"RCLM" + struct.pack("<BBHI", 1, kind, 0, 0))
        head = s.recv(12, socket.MSG_WAITALL)
        size = struct.unpack("<I", head[8:])[0]
        return head[5], struct.unpack(f"<{size // 8}Q", s.recv(size, socket.MSG_WAITALL))


def until(check, what, timeout=10):
    end = time.time() + timeout
    while time.time() < end:
        if check():
            return
        time.sleep(0.05)
    raise AssertionError(f"timed out: {what}")


def http(method, path):
    return urllib.request.urlopen(urllib.request.Request(f"http://127.0.0.1:18080{path}", method=method)).read()


def answers(path):
    try:
        return ask(path, 2)[0] == 0x82
    except ConnectionRefusedError:  # The file exists between bind() and listen().
        return False


def serving():
    try:
        return http("GET", "/healthz")
    except OSError:
        return False


with tempfile.TemporaryDirectory() as tmp:
    env = {**os.environ, "LD_PRELOAD": LIB, "RECLAIM_SOCKET_DIR": tmp, "BURSTD_LISTEN_PORT": "18080"}
    p = subprocess.Popen([BURSTD], env=env)
    try:
        sock = pathlib.Path(tmp, f"{p.pid}.sock")
        until(sock.exists, "socket")
        until(serving, "http")
        http("POST", "/burst?mb=200&hold_ms=0")
        kind, values = ask(sock, 2)
        ours, theirs = dict(zip(FIELDS, values)), json.loads(http("GET", "/stats"))
        assert kind == 0x82
        assert ours["dirty"] > 100 * MIB, ours
        assert abs(ours["dirty"] - theirs["dirty"]) < 8 * MIB, (ours, theirs)
        kind, (before, after, micros) = ask(sock, 3)
        assert kind == 0x83 and micros > 0
        assert ask(sock, 2)[1][FIELDS.index("dirty")] < 8 * MIB
        print(f"ok: purge freed {(before - after) / MIB:.0f} MiB in {micros} us")
    finally:
        p.terminate()
        p.wait(5)

    # A host without jemalloc must run normally and get no socket.
    out = subprocess.run(["python3", "-c", "print('alive')"], env=env, capture_output=True, text=True)
    assert out.returncode == 0 and out.stdout == "alive\n" and "no usable jemalloc" in out.stderr, out
    print("ok: host without jemalloc is unaffected")

# burstd leaves with _exit(), so its socket file is still there. Use a clean directory.
with tempfile.TemporaryDirectory() as tmp:
    env["RECLAIM_SOCKET_DIR"] = tmp
    # A forked child with jemalloc gets its own socket; one that execs does not.
    # jemalloc is preloaded here because Python is linked with glibc malloc.
    both = {**env, "LD_PRELOAD": f"/usr/local/lib/libjemalloc.so.2:{LIB}"}
    code = "import os,time,sys\npid=os.fork()\ntime.sleep(3)\nif pid: os.waitpid(pid,0)"
    parent = subprocess.Popen(["python3", "-c", code], env=both)
    until(lambda: len(list(pathlib.Path(tmp).glob("*.sock"))) == 2, "sockets for parent and child")
    for s in pathlib.Path(tmp).glob("*.sock"):
        until(lambda: answers(s), "stats from parent and child")
    assert parent.wait(10) == 0
    until(lambda: not list(pathlib.Path(tmp).glob("*.sock")), "sockets removed at exit")
    print("ok: fork and clean exit")

    r = subprocess.run([AGENTD, "serve"], env={**os.environ, "RECLAIM_SOCKET_DIR": tmp}, capture_output=True, text=True)
    assert r.returncode == 1 and "RECLAIM_TLS_DIR" in r.stderr, r
    print("ok: sidecar refuses to start without credentials")
