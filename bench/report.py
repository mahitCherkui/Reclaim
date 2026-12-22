#!/usr/bin/env python3
"""Builds docs/performance.md, the charts, the results in README.md, results/summary.json and results/resume-metrics.json
from the raw results. No number is typed by hand.

Missing result files are reported as not run, never filled in.
"""
import json
import pathlib
import statistics
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "experiments"))
from common import RESULTS, med, spread  # noqa: E402

# Validated colorblind-safe order (light background). A color belongs to an arm in every chart.
COLOR = {"fixed": "#9c9c9c", "fixed-tuned": "#f2a600", "observe": "#ee7fac", "enforce": "#257de0", "enforce-follow": "#6a4ce2", "enforce-tuned": "#00b894",
         "vpa-default": "#f47230", "vpa-fast": "#ec4647", "vpa-fast-tuned": "#008a17"}
INK, SOFT, GRID = "#191919", "#666666", "#e7e7e7"
out, summary = [], {}


def load(name):
    path = RESULTS / f"bench-{name}.json"
    return json.loads(path.read_text()) if path.exists() else None


def table(head, rows):
    out.extend(["| " + " | ".join(head) + " |", "|" + "---|" * len(head)] + ["| " + " | ".join(map(str, r)) + " |" for r in rows] + [""])


def pct(a, b):
    """Change from b to a, as a signed percentage."""
    return f"{100 * (a / b - 1):+.0f}%"


def esc(text):
    return str(text).replace("&", "&amp;").replace("<", "&lt;")


def bars(path, title, groups, unit):
    """Grouped horizontal bars: groups = [(name, [(arm, value, low, high)])]. Whiskers show the range over runs."""
    left, width, bar, gap = 190, 520, 14, 16
    top = max(h for _, g in groups for *_, h in g) * 1.05
    y, body = 56, []
    for name, items in groups:
        body.append(f'<text x="16" y="{y + 11}" fill="{INK}" font-weight="600">{esc(name)}</text>')
        y += 20
        for arm, v, low, high in items:
            w = v / top * width
            body.append(f'<text x="{left - 8}" y="{y + 11}" fill="{SOFT}" text-anchor="end">{esc(arm)}</text>')
            body.append(f'<path d="M{left} {y}h{max(w - 4, 0):.1f}q4 0 4 4v{bar - 8}q0 4 -4 4h-{max(w - 4, 0):.1f}z" fill="{COLOR[arm]}"/>')
            if high > low:
                a, b, m = left + low / top * width, left + high / top * width, y + bar / 2
                body.append(f'<path d="M{a:.1f} {m}H{b:.1f}M{a:.1f} {m - 3}v6M{b:.1f} {m - 3}v6" stroke="{INK}" fill="none"/>')
            body.append(f'<text x="{left + max(w, high / top * width) + 6:.1f}" y="{y + 11}" fill="{INK}">{v:,.0f}</text>')
            y += bar + 2
        y += gap
    svg = (f'<svg xmlns="http://www.w3.org/2000/svg" width="{left + width + 70}" height="{y}" font-family="system-ui,sans-serif" font-size="12">'
           f'<rect width="100%" height="100%" fill="#ffffff"/><text x="16" y="24" fill="{INK}" font-size="15" font-weight="600">{esc(title)}</text>'
           f'<text x="16" y="42" fill="{SOFT}">{esc(unit)}</text>' + "".join(body) + "</svg>\n")
    (ROOT / "docs/images" / path).write_text(svg)


def lines(path, title, unit, series, step=()):
    """series = [(name, color, [(t, v)])] on one axis."""
    w, h, left, top = 720, 260, 56, 60
    tmax, vmax = max(t for *_, s in series for t, _ in s), max(v for *_, s in series for _, v in s) * 1.08
    X, Y = lambda t: left + t / tmax * (w - left - 20), lambda v: top + (1 - v / vmax) * (h - top - 30)
    body = []
    for v in range(0, int(vmax), 200):
        body.append(f'<path d="M{left} {Y(v):.1f}H{w - 20}" stroke="{GRID}"/><text x="{left - 8}" y="{Y(v) + 4:.1f}" fill="{SOFT}" text-anchor="end">{v}</text>')
    for t in range(0, int(tmax) + 1, 30):
        body.append(f'<text x="{X(t):.1f}" y="{h - 10}" fill="{SOFT}" text-anchor="middle">{t} s</text>')
    x = left
    for name, color, points in series:
        d = f"M{X(points[0][0]):.1f} {Y(points[0][1]):.1f}"
        for t, v in points[1:]:
            d += f"H{X(t):.1f}V{Y(v):.1f}" if name in step else f"L{X(t):.1f} {Y(v):.1f}"
        body.append(f'<path d="{d}" stroke="{color}" stroke-width="2" fill="none"/>')
        body.append(f'<rect x="{x}" y="38" width="12" height="3" fill="{color}"/><text x="{x + 17}" y="43" fill="{INK}">{esc(name)}</text>')
        x += 30 + 7 * len(name)
    svg = (f'<svg xmlns="http://www.w3.org/2000/svg" width="{w}" height="{h}" font-family="system-ui,sans-serif" font-size="12"><rect width="100%" height="100%" fill="#ffffff"/>'
           f'<text x="16" y="24" fill="{INK}" font-size="15" font-weight="600">{esc(title)}</text><text x="{w - 20}" y="24" fill="{SOFT}" text-anchor="end">{esc(unit)}</text>'
           + "".join(body) + "</svg>\n")
    (ROOT / "docs/images" / path).write_text(svg)


def memory(d):
    runs, patterns, arms = d["runs"], list(d["parameters"]["patterns"]), list(dict.fromkeys(r["arm"] for r in d["runs"]))
    patterns = [p for p in patterns if any(r["pattern"] == p for r in runs)]
    get = lambda arm, pat, key: [r[key] for r in runs if r["arm"] == arm and r["pattern"] == pat]
    out.append(f"## Memory\n\nEvery approach serves the same traffic at the same time: 64 MiB live, bursts of 400 to 600 MiB, {d['parameters']['seconds']} s, "
               f"{d['parameters']['reps']} runs. Cells are the median [lowest-highest] of the time average, in MiB. Reserved memory includes the sidecar "
               f"({d['parameters']['sidecar_mb']} MiB). Policy windows are shortened to {d['parameters']['policy']['window']}, and the traffic with them.\n\n"
               "![Reserved memory](images/memory-reserved.svg)\n\n**Reserved** (what the scheduler counts)\n")
    table(["Traffic"] + arms, [[p] + [spread(get(a, p, "reserved_avg"), "{:.0f}") for a in arms] for p in patterns])
    out.append("**Used** (what the node really holds, without the sidecar)\n")
    table(["Traffic"] + arms, [[p] + [spread(get(a, p, "used_avg"), "{:.0f}") for a in arms] for p in patterns])
    out.append("**Everything else, over all runs**\n")
    rows = []
    for a in arms:
        r = [x for x in runs if x["arm"] == a]
        rows.append([a, len(r), f"{sum(x['shrinks'] for x in r):.0f}", f"{sum(x['shrinks_failed'] for x in r):.0f}", f"{sum(x['grows'] for x in r):.0f}",
                     sum(x["oom_kills"] for x in r), sum(x["restarts"] for x in r), sum(sum(x["errors"].values()) for x in r)])
    table(["Approach", "Runs", "Shrinks", "Failed shrinks", "Growths", "OOM kills", "Restarts", "Failed requests"], rows)
    bars("memory-reserved.svg", "Reserved memory by traffic pattern", [(p, [(a, med(v), min(v), max(v)) for a in arms if a not in ("observe", "fixed-tuned")
         for v in [get(a, p, "reserved_avg")]]) for p in patterns], "MiB, time average, median of runs; whiskers show the range. fixed-tuned equals fixed. Lower is better.")
    saved = {p: 100 * (1 - med(get("enforce", p, "reserved_avg")) / med(get("fixed", p, "reserved_avg"))) for p in patterns}
    one = lambda a, skip=(): [statistics.mean(r["reserved_avg"] for r in runs if r["arm"] == a and r["rep"] == rep and r["pattern"] not in skip) for rep in sorted({r["rep"] for r in runs})]
    # A killed container restarts small, which would flatter whoever was killed.
    killed = {p for p in patterns if any(r["oom_kills"] for r in runs if r["pattern"] == p and r["arm"] in ("fixed", "enforce"))}
    kills = {a: {p: n for p in patterns if (n := sum(r["oom_kills"] for r in runs if r["arm"] == a and r["pattern"] == p))} for a in arms}
    out.append("OOM kills by traffic: " + "; ".join(f"`{a}` " + ", ".join(f"{p} {n}" for p, n in k.items()) for a, k in kills.items() if k) + ".\n")
    summary["memory"] = {"reserved_reduction_percent": {k: round(v, 1) for k, v in saved.items()},
                         "reserved_mean_over_patterns_mib": {a: round(med(one(a)), 1) for a in arms},
                         "enforce_vs_fixed_percent": round(100 * (1 - med(one("enforce")) / med(one("fixed"))), 1),
                         "patterns_with_kills_in_fixed_or_enforce": sorted(killed), "oom_kills_by_pattern": kills,
                         "enforce_vs_fixed_percent_without_those": round(100 * (1 - med(one("enforce", killed)) / med(one("fixed", killed))), 1),
                         "used_mean_over_patterns_mib": {a: round(statistics.mean(med(get(a, p, "used_avg")) for p in patterns), 1) for a in arms},
                         "oom_kills": {a: sum(r["oom_kills"] for r in runs if r["arm"] == a) for a in arms}, "runs": len(runs)}
    mine = sorted((x for x in runs if x["arm"] == "enforce" and x["pattern"] == "periodic"), key=lambda x: x["reserved_avg"])
    r = mine[len(mine) // 2]
    f = next(x for x in runs if x["arm"] == "fixed" and x["pattern"] == "periodic" and x["rep"] == r["rep"])
    lines("memory-timeline.svg", "One service, a 400 MiB burst every 45 s (median run)", "MiB", [("Reserved without Reclaim", COLOR["fixed"], f["series"]),
          ("Reserved with Reclaim", COLOR["enforce"], r["series"]), ("Used with Reclaim", COLOR["vpa-default"], r["used"])], step=("Reserved without Reclaim", "Reserved with Reclaim"))


def latency(d):
    runs, arms = d["runs"], list(dict.fromkeys(r["arm"] for r in d["runs"]))
    p = d["parameters"]
    get = lambda a, f: [f(r) for r in runs if r["arm"] == a]
    base = {r["rep"]: r for r in runs if r["arm"] == "fixed"}
    change = lambda a, f: [100 * (f(r) / f(base[r["rep"]]) - 1) for r in runs if r["arm"] == a]
    cpu = lambda r: (r["app"]["cpu_s"] + (r["sidecar"] or {"cpu_s": 0})["cpu_s"]) / r["work"]["count"]
    requests = sum(r["work"]["count"] for r in runs)
    out.append(f"## Latency and CPU\n\n{p['rate']:,} requests a second (open loop, about 1 MiB allocated and hashed each) with a 300 MiB burst every 20 s, "
               f"{p['seconds']} s, {p['reps']} runs, {requests:,} requests in total. Cells are medians [range].\n")
    table(["Approach", "p50, ms", "p95, ms", "p99, ms", "p99.9, ms", "Requests/s", "Service CPU, s", "Sidecar CPU, s", "Page faults, k", "Shrinks", "Failed"],
          [[a] + [spread(get(a, lambda r, k=k: r["work"][k] / 1000), "{:.2f}") for k in ("p50_us", "p95_us", "p99_us", "p999_us")]
           + [spread(get(a, lambda r: r["rps"]), "{:.0f}"), spread(get(a, lambda r: r["app"]["cpu_s"])), spread(get(a, lambda r: r["sidecar"]["cpu_s"]), "{:.2f}") if runs[[x["arm"] for x in runs].index(a)]["sidecar"] else "none",
              spread(get(a, lambda r: r["app"]["minor_faults"] / 1000), "{:.0f}"), f"{sum(get(a, lambda r: r['shrinks'])):.0f}", sum(get(a, lambda r: sum(r["errors"].values())))] for a in arms])
    out.append("Change against `fixed` in the same repetition:\n")
    table(["Approach", "p50", "p99", "p99.9", "CPU per request (service + sidecar)"],
          [[a] + [spread(change(a, f), "{:+.1f}") + " %" for f in (lambda r: r["work"]["p50_us"], lambda r: r["work"]["p99_us"], lambda r: r["work"]["p999_us"], cpu)] for a in arms if a != "fixed"])
    summary["latency"] = {"requests": requests, "failed": sum(sum(r["errors"].values()) for r in runs), "operator": d["operator"],
                          "change_percent_median": {a: {"p50": round(med(change(a, lambda r: r["work"]["p50_us"])), 1), "p99": round(med(change(a, lambda r: r["work"]["p99_us"])), 1),
                                                        "p999": round(med(change(a, lambda r: r["work"]["p999_us"])), 1), "cpu": round(med(change(a, cpu)), 1)} for a in arms if a != "fixed"},
                          "sidecar_cpu_cores": round(med([r["sidecar"]["cpu_s"] / p["seconds"] for r in runs if r["sidecar"]]), 4),
                          "sidecar_memory_mib": round(med([r["sidecar_mem"] for r in runs if r["sidecar_mem"]]), 1)}
    s = summary["latency"]
    out.append(f"The sidecar used {s['sidecar_cpu_cores'] * 1000:.1f} millicores and {s['sidecar_memory_mib']:.0f} MiB (median).\n")


def overhead(d):
    out.append(f"## Cost of one reading and one purge\n\nA full reading takes {d['get_stats_us']['p50']:.0f} us (p50) and {d['get_stats_us']['p99']:.0f} us (p99) over {d['parameters']['reads']:,} calls, "
               "from the client's call to its answer, without TLS. Purging everything after a burst:\n")
    sizes = sorted({p["burst_mb"] for p in d["purges"]})
    pick = lambda mb, k: [p[k] for p in d["purges"] if p["burst_mb"] == mb]
    table(["Burst, MiB", "Freed, MiB", "Purge, ms"], [[mb, spread(pick(mb, "freed_mib"), "{:.0f}"), spread(pick(mb, "ms"))] for mb in sizes])
    summary["overhead"] = {"get_stats_us": d["get_stats_us"], "purge_ms": {str(mb): round(med(pick(mb, "ms")), 1) for mb in sizes}}


def ms(v):
    return "n/a" if v is None else f"{1000 * v:.0f}"


def reliability(d):
    out.append(f"## Endurance\n\n{d['parameters']['seconds']} s of bursts every {d['parameters']['every_s']} s on the same pods. `fixed` uses instant bursts with `limitPolicy: Fixed`, "
               "`follow` uses bursts that build up over 3 s with `Follow`. *Stopped before resizing* means the operator purged, measured, and decided that a resize was not safe or not worth it. "
               "*Failed resizes* were sent to Kubernetes and not applied in time.\n")
    rows = []
    for name, g in d["groups"].items():
        r = g["resizes"]
        shrink = {k.split(":")[1]: v for k, v in r.items() if k.startswith("shrink:")}
        ok = shrink.get("applied", 0)
        stopped = sum(shrink.get(k, 0) for k in ("UsageAboveTarget", "PurgeFailed", "AgentUnreachable"))
        failed = sum(shrink.values()) - ok - stopped
        s = {"cycles_started": sum(shrink.values()), "shrinks_applied": ok, "stopped_before_resizing": stopped, "failed_resizes": failed,
             "applied_percent_of_resizes": round(100 * ok / (ok + failed), 2), "applied_percent_of_cycles": round(100 * ok / sum(shrink.values()), 2),
             "grows": r.get("grow:applied", 0), "oom_kills": g["oom_kills"], "restarts": g["restarts"], "requests": g["requests"], "failed_requests": g["failed_requests"],
             "by_reason": {k: v for k, v in r.items() if not k.endswith(":applied")}}
        summary.setdefault("reliability", {})[name] = s
        rows.append([name, g["pods"], f"{ok:.0f}", f"{stopped:.0f}", f"{failed:.0f}", f"{s['applied_percent_of_resizes']}% / {s['applied_percent_of_cycles']}%", f"{s['grows']:.0f}", g["oom_kills"], g["restarts"],
                     f"{g['requests']:,}", g["failed_requests"], f"{g['purged_gib']:.0f}", f"{ms(g['shrink_s']['0.5'])} / {ms(g['shrink_s']['0.99'])}", f"{ms(g['grow_patch_s']['0.5'])} / {ms(g['grow_patch_s']['0.99'])}"])
    table(["Policy", "Pods", "Shrinks applied", "Stopped before resizing", "Failed resizes", "Applied, of resizes / of all cycles", "Growths", "OOM kills", "Restarts", "Requests", "Failed requests", "Purged, GiB",
           "Shrink p50 / p99, ms", "Growth patch p50 / p99, ms"], rows)
    reasons = {f"{n} {k}": v for n, g in d["groups"].items() for k, v in g["resizes"].items() if not k.endswith(":applied")}
    if reasons:
        out.append("By reason: " + ", ".join(f"{k} {v:.0f}" for k, v in reasons.items()) + ".\n")


def scale(d):
    out.append(f"## Scale\n\nOne policy over more and more small pods on one node, all bursting together every {d['parameters']['every_s']} s. The node runs out before the operator does, so this is a lower bound.\n")
    table(["Pods", "Managed", "Resizes/min", "Failed resizes", "Reconcile p50 / p99, ms", "Growth patch p50 / p99, ms", "Operator CPU, cores", "Operator memory, MiB", "Restarts", "Failed bursts"],
          [[s["pods"], f"{s['managed']:.0f}", f"{s['resizes_per_min']:.0f}", f"{s['failed_resizes']:.0f}", f"{ms(s['reconcile_s']['0.5'])} / {ms(s['reconcile_s']['0.99'])}",
            f"{ms(s['grow_patch_s']['0.5'])} / {ms(s['grow_patch_s']['0.99'])}", f"{s['cpu_cores']:.3f}", f"{s['memory_mib']:.0f}", s["restarts"], f"{s['failed_bursts']}/{s['bursts']}"] for s in d["steps"]])
    summary["scale"] = d["steps"][-1]


def faults(d):
    s = d["scenarios"]
    out.append(f"## Faults\n\n{sum(x['passed'] for x in s)} of {len(s)} scenarios behaved as expected. The probe sends a request to the service every 100 ms throughout.\n")
    rows = []
    for x in s:
        i = x.get("impact")
        rows.append([x["scenario"], x["expected"], "yes" if x["passed"] else f"**no**: {x['error'][:120]}", f"{x['recovery_s']} s" if x.get("recovery_s") else "n/a",
                     f"{i['failed']}/{i['probes']}" if i and i["probes"] else "n/a", f"{i['longest_gap_s']} s" if i and i["probes"] else "n/a", i["app_restarts"] if i else "n/a"])
    table(["Fault", "Expected", "Happened", "Recovery", "Failed probes", "Longest gap", "Service restarts"], rows)
    summary["faults"] = {"scenarios": len(s), "passed": sum(x["passed"] for x in s)}


def redis(d):
    runs, arms = d["runs"], list(dict.fromkeys(r["arm"] for r in d["runs"]))
    get = lambda a, f: [f(r) for r in runs if r["arm"] == a]
    out.append(f"## Redis\n\nThe official `{d['parameters']['image']}` image, unmodified, with `libreclaim.so` preloaded. About 300 MiB are written and deleted every 40 s, for {d['parameters']['seconds']} s, {d['parameters']['reps']} pods per approach at the same time. "
               "\"Small\" is a stream of small GETs and SETs between bursts.\n")
    table(["Approach", "Reserved, MiB", "Used, MiB", "Small p99, ms", "Small requests/s", "Shrinks", "Restarts", "OOM kills", "Marker keys kept"],
          [[a, spread(get(a, lambda r: r["reserved_avg"]), "{:.0f}"), spread(get(a, lambda r: r["used_avg"]), "{:.0f}"), spread(get(a, lambda r: med([x["p99_ms"] for x in r["small"]])), "{:.2f}"),
            spread(get(a, lambda r: med([x["rps"] for x in r["small"]])), "{:.0f}"), f"{sum(get(a, lambda r: r['shrinks'])):.0f}", sum(get(a, lambda r: r["restarts"])), sum(get(a, lambda r: r["oom_kills"])),
            f"{min(get(a, lambda r: r['markers']))}/1000"] for a in arms])
    if d.get("speed"):
        pick = lambda a, t, k: [x[k] for x in d["speed"] if x["arm"] == a and x["test"] == t]
        base = lambda a, t: [100 * (x["rps"] / next(y["rps"] for y in d["speed"] if (y["arm"], y["test"], y["round"]) == ("fixed", t, x["round"])) - 1) for x in d["speed"] if x["arm"] == a and x["test"] == t]
        out.append("In the table above all servers run at once, so its speeds show contention more than cost. One server at a time, 300,000 requests per sample, order rotated:\n")
        table(["Approach", "SET requests/s", "GET requests/s", "SET against `fixed`", "GET against `fixed`", "SET p99, ms", "GET p99, ms"],
              [[a, spread(pick(a, "SET", "rps"), "{:.0f}"), spread(pick(a, "GET", "rps"), "{:.0f}"), spread(base(a, "SET"), "{:+.1f}") + " %", spread(base(a, "GET"), "{:+.1f}") + " %",
                spread(pick(a, "SET", "p99_ms"), "{:.2f}"), spread(pick(a, "GET", "p99_ms"), "{:.2f}")] for a in arms])
        summary["redis_speed_change_percent"] = {a: {t: round(med(base(a, t)), 1) for t in ("SET", "GET")} for a in arms if a != "fixed"}
    m = {a: med(get(a, lambda r: r["reserved_avg"])) for a in arms}
    u = {a: med(get(a, lambda r: r["used_avg"])) for a in arms}
    summary["redis"] = {"reserved_mib": m, "used_mib": u, "reserved_reduction_percent": round(100 * (1 - m["enforce"] / m["fixed"]), 1), "used_reduction_percent": round(100 * (1 - u["enforce"] / u["fixed"]), 1)}


def vpa(d):
    runs, arms, pats = d["runs"], list(dict.fromkeys(r["arm"] for r in d["runs"])), list(dict.fromkeys(r["pattern"] for r in d["runs"]))
    get = lambda a, p, k: [r[k] for r in runs if r["arm"] == a and r["pattern"] == p]
    out.append(f"## Against the Vertical Pod Autoscaler\n\nVPA {d['parameters']['vpa']} with `InPlaceOrRecreate`, {d['parameters']['seconds'] // 60} minutes, {d['parameters']['reps']} runs. VPA is built to follow daily patterns and remembers peaks for days, so "
               "`vpa-default` barely moves in this time by design. `vpa-fast` is the same code with its time constants cut to about a minute. `idle` is one burst and then quiet, `periodic` a 20 s burst every 2 minutes.\n")
    table(["Approach"] + [f"{p}: {x}" for p in pats for x in ("reserved, MiB", "resizes", "pods replaced", "OOM kills")],
          [[a] + [c for p in pats for c in (spread(get(a, p, "reserved_avg"), "{:.0f}"), spread(get(a, p, "resizes"), "{:.0f}"), sum(x - 1 for x in get(a, p, "pods_seen")), sum(get(a, p, "oom_kills")))] for a in arms])
    summary["vpa"] = {p: {a: round(med(get(a, p, "reserved_avg")), 1) for a in arms} for p in pats}


def scorecard(data):
    """The goals set before measuring, against what was measured: (goal, hoped for, measured, met)."""
    rows = []
    if "memory" in summary:
        m = summary["memory"]
        each = m["reserved_reduction_percent"]
        rows.append(("Less reserved memory than fixed sizing, sidecar included", "30 to 50%", f"{m['enforce_vs_fixed_percent']}% on average over {len(each)} traffic patterns ({min(each.values()):.0f}% to {max(each.values()):.0f}%)",
                     m["enforce_vs_fixed_percent"] >= 30))
    if "reliability" in summary:
        r = summary["reliability"]["fixed"]
        ran = [g for g in summary["reliability"].values()]
        rows.append(("Resizes that Kubernetes applied", "99% or more", f"{r['applied_percent_of_resizes']}% ({r['shrinks_applied']:.0f} of {r['shrinks_applied'] + r['failed_resizes']:.0f}). "
                     f"Counting shrinks the operator stopped itself: {r['applied_percent_of_cycles']}% of {r['cycles_started']:.0f}", r["applied_percent_of_resizes"] >= 99))
        rows.append(("Shrink cycles in one run", "1,000 or more", f"{sum(g['shrinks_applied'] for g in ran):,.0f}", sum(g["shrinks_applied"] for g in ran) >= 1000))
        rows.append(("Restarts and OOM kills in that run", "0", f"default `Fixed`: {r['restarts']} and {r['oom_kills']}; `Follow`: {summary['reliability']['follow']['restarts']} and {summary['reliability']['follow']['oom_kills']}",
                     all(g["restarts"] + g["oom_kills"] == 0 for g in ran)))
    if "latency" in summary:
        c = summary["latency"]["change_percent_median"]["enforce"]
        rows.append(("Extra CPU per request", "under 2%", f"{c['cpu']:+.1f}%", c["cpu"] < 2))
        rows.append(("Extra p99 latency", "under 5%", f"{c['p99']:+.1f}%", c["p99"] < 5))
        n, mine = summary["latency"]["requests"], sum(r["work"]["count"] for r in data["latency"]["runs"] if r["arm"] == "enforce")
        rows.append(("Requests in the latency test", "1,000,000 or more", f"{n:,}, of which {mine:,} with Reclaim enforcing; {summary['latency']['failed']} failed", n >= 1_000_000))
    if "scale" in summary:
        s = summary["scale"]
        rows.append(("Pods managed at once", "100 or more", f"{s['managed']:.0f} on one node", s["managed"] >= 100))
    if "faults" in summary:
        f = summary["faults"]
        rows.append(("Fault scenarios handled as expected", "10 or more", f"{f['passed']} of {f['scenarios']}", f["passed"] >= 10 and f["passed"] == f["scenarios"]))
    return rows


def readme(data):
    path = ROOT / "README.md"
    text = path.read_text()
    begin, end = "<!-- results: written by `make report` -->\n", "<!-- end of results -->"
    if begin not in text:
        return
    lines_ = ["", "| Goal, set before measuring | Hoped for | Measured | Met |", "|---|---|---|---|"]
    lines_ += [f"| {g} | {h} | {m} | {'yes' if ok else '**no**'} |" for g, h, m, ok in scorecard(data)] + [""]
    if "memory" in summary:
        arms = [a for a in summary["memory"]["reserved_mean_over_patterns_mib"]]
        lines_ += ["Averages over all traffic patterns, MiB:", "", "| | " + " | ".join(f"`{a}`" for a in arms) + " |", "|---|" + "---|" * len(arms)]
        for title, key in (("Reserved, with sidecar", "reserved_mean_over_patterns_mib"), ("Used", "used_mean_over_patterns_mib")):
            lines_.append(f"| {title} | " + " | ".join(f"{summary['memory'][key][a]:.0f}" for a in arms) + " |")
        lines_ += ["| OOM kills | " + " | ".join(str(summary["memory"]["oom_kills"][a]) for a in arms) + " |", ""]
    head, rest = text.split(begin)
    path.write_text(head + begin + "\n".join(lines_) + end + rest.split(end)[1])


def resume(data):
    """Every measured claim with where it comes from."""
    where = {"memory": "One laptop and node, compressed time scale, synthetic traffic that favours resizing", "latency": "One laptop; client and server share the machine",
             "reliability": "One run of one synthetic service", "scale": "One node; small pods; API server on the same machine", "faults": "Injected in kind, one run each",
             "redis": "One node, one write pattern", "vpa": "VPA is tuned far outside its intended time scale", "overhead": "Without TLS, in one container"}
    metrics = {}
    for k, d in data.items():
        if d and k in summary:
            e = d["environment"]
            metrics[k] = {"values": summary[k], "source": f"results/bench-{k}.json", "calculation": f"bench/report.py, function {k}()", "command": f"make benchmark-{k} report",
                          "baseline": {"memory": "fixed", "latency": "fixed, same repetition", "redis": "fixed", "vpa": "fixed"}.get(k, "none"),
                          "environment": {x: e.get(x) for x in ("date", "git_commit", "git_dirty", "host_cpu", "vm_kernel", "vm_cpus", "vm_memory_bytes")}, "limitations": where[k]}
    (RESULTS / "resume-metrics.json").write_text(json.dumps(metrics, indent=1) + "\n")


SECTIONS = {"memory": memory, "vpa": vpa, "latency": latency, "overhead": overhead, "reliability": reliability, "scale": scale, "faults": faults, "redis": redis}


def main():
    data = {k: load(k) for k in SECTIONS}
    env = next(d for d in data.values() if d)["environment"]
    out.extend(["# Performance\n", "Generated by `make report` from the raw data in [results/](../results). Do not edit by hand. How it was measured: [benchmarking.md](benchmarking.md).\n",
                f"{env.get('host_cpu', env['host'])}, Linux {env['vm_kernel']} VM with {env['vm_cpus']} CPUs and {env['vm_memory_bytes'] / 2**30:.1f} GiB, "
                f"{env['versions']['KIND_NODE_IMAGE'].split('@')[0]}, jemalloc {env['versions']['JEMALLOC_VERSION']}. One laptop and one node: compare the approaches with each other, not with other machines.\n"])
    notes = ROOT / "docs/performance-notes.md"
    at = len(out)
    for k, fn in SECTIONS.items():
        if data[k]:
            fn(data[k])
        else:
            out.append(f"## {k}\n\nNot run.\n")
    if notes.exists():  # Numbers in the notes come from the summary: {memory[used_mean_over_patterns_mib][fixed]}
        try:
            out.insert(at, notes.read_text().format(**summary))
        except KeyError as e:
            print("notes left out, no data for", e)
    (ROOT / "docs/performance.md").write_text("\n".join(out).rstrip() + "\n")
    (RESULTS / "summary.json").write_text(json.dumps(summary, indent=1) + "\n")
    readme(data)
    resume(data)
    print("wrote docs/performance.md, README.md, results/summary.json, results/resume-metrics.json; sections without data:", [k for k, d in data.items() if not d] or "none")


if __name__ == "__main__":
    main()
