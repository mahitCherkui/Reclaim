#!/usr/bin/env python3
"""Runs real binaries: burstd on real jemalloc with libreclaim.so preloaded, plus the sidecar."""
import json
import os
import pathlib
import signal
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import time
import urllib.request

BURSTD, LIB, AGENTD = sys.argv[1:4]
MIB = 1 << 20
FIELDS = "current max anon inactive_file oom_kills psi10 psi_total allocated active resident dirty muzzy active_file shmem kernel swap".split()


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
        kind, (before, after, micros, cost, cpu, elapsed) = ask(sock, 3)
        assert kind == 0x83 and micros > 0
        assert 0 < cost and 0 < cpu and 0 < elapsed < 60e6, (cost, cpu, elapsed)
        assert ask(sock, 2)[1][FIELDS.index("dirty")] < 8 * MIB
        print(f"ok: purge freed {(before - after) / MIB:.0f} MiB in {micros} us")
        # The estimate of what giving memory back costs, against the truth: a burst that has to fault
        # its memory in again, less the same burst right after, which does not.
        cpu_ms = lambda: 1e3 * time.clock_gettime((~p.pid << 3) | 2)  # CPU clock of another process, see clock_getcpuclockid
        def burst():
            start = cpu_ms()
            http("POST", "/burst?mb=200&hold_ms=0")
            return cpu_ms() - start
        estimates, truths = [], []
        for _ in range(7):
            before, after, micros, cost, _, _ = ask(sock, 3)[1]
            cold = burst()
            truths.append(cold - burst() + micros / 1e3)
            estimates.append(ask(sock, 3)[1][3] / 1e3)
        # Other work on the machine can only add to the measured cost, so its minimum is the best value.
        estimate, truth = sorted(estimates)[3], min(truths)
        print(f"ok: a purge was estimated to cost {estimate:.0f} ms of CPU and cost {truth:.0f} ms (estimates {min(estimates):.0f}-{max(estimates):.0f}, measured {min(truths):.0f}-{max(truths):.0f})")
        assert truth / 4 < estimate < truth * 4, (estimates, truths)
    finally:
        p.terminate()
        p.wait(5)

    # A host without jemalloc must run normally and get no socket.
    out = subprocess.run(["python3", "-c", "print('alive')"], env=env, capture_output=True, text=True)
    assert out.returncode == 0 and out.stdout == "alive\n" and "no usable jemalloc 5" in out.stderr, out
    print("ok: host without jemalloc is unaffected")

# burstd leaves with _exit(), so its socket file is still there. Use a clean directory.
with tempfile.TemporaryDirectory() as tmp:
    env["RECLAIM_SOCKET_DIR"] = tmp
    # A forked child with jemalloc gets its own socket.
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

    # A daemon: the child closes every descriptor at once, while the library still waits to bind.
    code = "import os,time\npid=os.fork()\nif not pid: os.closerange(3, 256)\ntime.sleep(3)\nif pid: os.waitpid(pid,0)"
    parent = subprocess.Popen(["python3", "-c", code], env=both)
    until(lambda: len(list(pathlib.Path(tmp).glob("*.sock"))) == 2, "a socket for a child that closed everything")
    for s in pathlib.Path(tmp).glob("*.sock"):
        until(lambda: answers(s), "stats from the daemon")
    assert parent.wait(10) == 0
    print("ok: a forked child that closes all descriptors")

    # A child that leaves without cleaning up, and one that turns into another program.
    code = "import os,sys\npid=os.fork()\nif not pid: os._exit(0)\nos.waitpid(pid,0)\npid=os.fork()\nif not pid: os.execv('/bin/true',['true'])\nsys.exit(os.waitpid(pid,0)[1])"
    assert subprocess.run(["python3", "-c", code], env=both, timeout=10).returncode == 0
    print("ok: children that exit or exec at once")

    r = subprocess.run([AGENTD, "serve"], env={**os.environ, "RECLAIM_SOCKET_DIR": tmp}, capture_output=True, text=True, timeout=20)
    assert r.returncode == 1 and "RECLAIM_TLS_DIR" in r.stderr, r
    print("ok: sidecar refuses to start without credentials")

# Certificates that are replaced while the sidecar runs.
with tempfile.TemporaryDirectory() as tmp:
    d = pathlib.Path(tmp)
    openssl = lambda *args: subprocess.run(["openssl", *map(str, args)], check=True, capture_output=True)

    def certificates(to):
        """A new CA with a certificate for the sidecar and one for the operator."""
        to.mkdir()
        openssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", "/CN=ca", "-days", 1, "-keyout", to / "ca.key", "-out", to / "ca.crt")
        for name, cn in (("tls", "reclaim-agent"), ("client", "reclaim-operator")):
            openssl("req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", f"/CN={cn}", "-addext", f"subjectAltName=DNS:{cn}", "-keyout", to / f"{name}.key", "-out", to / f"{name}.csr")
            openssl("x509", "-req", "-in", to / f"{name}.csr", "-CA", to / "ca.crt", "-CAkey", to / "ca.key", "-CAcreateserial", "-copy_extensions", "copy", "-days", 1, "-out", to / f"{name}.crt")

    def accepted(certs):
        """Whether both sides accept each other. With TLS 1.3 a refused client only learns of it when it reads."""
        ctx = ssl.create_default_context(cafile=certs / "ca.crt")
        ctx.verify_flags &= ~ssl.VERIFY_X509_STRICT  # Newer Pythons want extensions these small certificates lack.
        ctx.load_cert_chain(certs / "client.crt", certs / "client.key")
        ctx.set_alpn_protocols(["h2"])
        try:
            with socket.create_connection(("127.0.0.1", 19443), 2) as raw, ctx.wrap_socket(raw, server_hostname="reclaim-agent") as s:
                s.sendall(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + bytes(3) + b"\x04" + bytes(5))
                return len(s.recv(9)) > 0
        except OSError:
            return False

    certificates(d / "old")
    certificates(d / "new")
    # As the kubelet does it: the directory is a link that is switched in one step.
    (d / "tls").symlink_to("empty")  # The files come later.
    (d / "empty").mkdir()
    agent = subprocess.Popen([AGENTD, "serve"], env={**os.environ, "RECLAIM_SOCKET_DIR": tmp, "RECLAIM_TLS_DIR": str(d / "tls"), "RECLAIM_TLS_REFRESH_S": "1", "RECLAIM_LISTEN": "127.0.0.1:19443"})
    try:
        time.sleep(1.5)
        assert agent.poll() is None, "a sidecar without certificates must wait, not exit"
        (d / "first").symlink_to("old")
        (d / "first").rename(d / "tls")
        until(lambda: accepted(d / "old"), "the first certificates")
        assert not accepted(d / "new")
        (d / "next").symlink_to("new")
        (d / "next").rename(d / "tls")
        until(lambda: accepted(d / "new"), "the new certificates")
        assert not accepted(d / "old")
        print("ok: rotated certificates are used without a restart")

        def child():
            """The process that serves. The first one only starts it again."""
            return int((pathlib.Path(f"/proc/{agent.pid}/task/{agent.pid}/children").read_text().split() or [0])[0])
        first = child()
        os.kill(first, signal.SIGKILL)
        until(lambda: child() not in (0, first) and accepted(d / "new"), "a new agent process after a crash")
        assert agent.poll() is None, "the container must not end with a crash"
        second = child()
        agent.terminate()
        assert agent.wait(5) == 0 and not os.path.exists(f"/proc/{second}"), "both must end when asked to"
        print("ok: a crashed agent is started again")
    finally:
        agent.terminate()
        agent.wait(5)
