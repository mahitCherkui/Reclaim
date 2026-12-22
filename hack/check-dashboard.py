#!/usr/bin/env python3
"""Runs every dashboard query against the demo's Prometheus and lists panels without data."""
import json
import pathlib
import subprocess
import sys
import time
import urllib.parse
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parent.parent
PORT = 19090
# Empty is right for these when nothing has gone wrong.
QUIET = {"Why resizes failed", "Pods refused"}

board = json.loads((ROOT / "deploy/monitoring/reclaim-dashboard.json").read_text())
forward = subprocess.Popen(["kubectl", "--context", "kind-reclaim", "-n", "reclaim-monitoring", "port-forward",
                            "svc/prometheus", f"{PORT}:9090"], stdout=subprocess.DEVNULL)
try:
    time.sleep(2)
    bad = 0
    for panel in board["panels"]:
        for t in panel.get("targets", []):
            q = t["expr"]
            for name, value in (("$__rate_interval", "1m"), ("$__range", "15m"), ("$namespace", ".*"), ("$policy", ".*"), ("$pod", ".*")):
                q = q.replace(name, value)
            url = f"http://127.0.0.1:{PORT}/api/v1/query?" + urllib.parse.urlencode({"query": q})
            try:
                result = json.load(urllib.request.urlopen(url))["data"]["result"]
            except urllib.error.HTTPError as e:
                result, panel["title"] = [], panel["title"] + " (invalid: " + json.load(e)["error"] + ")"
            values = [r["value"][1] for r in result]
            empty = not values or all(v == "NaN" for v in values)
            wrong = empty and panel["title"] not in QUIET
            bad += wrong
            print(f"{'EMPTY' if wrong else 'ok   '} {panel['title']} / {t['legendFormat']}: {', '.join(values[:3]) or '-'}")
    sys.exit(bad > 0)
finally:
    forward.terminate()
