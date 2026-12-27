#!/usr/bin/env python3
"""Writes the Grafana dashboard. Edit this file, not the JSON, then run `make dashboard`."""
import json
import pathlib

OUT = pathlib.Path(__file__).resolve().parent.parent / "deploy/monitoring/reclaim-dashboard.json"
# Colorblind-safe order for dark backgrounds. A series keeps its color in every panel.
BLUE, ORANGE, AQUA, YELLOW, MAGENTA = "#338ced", "#e76624", "#00a888", "#d28e05", "#e24d8b"
GRAY = "#9c9c9c"
GOOD, WARN, BAD = "#0aac23", "#fbb315", "#dc3c3d"
PHASES = (("Observing", GRAY), ("Stable", GOOD), ("Purging", AQUA), ("Verifying", YELLOW), ("Resizing", BLUE), ("Cooldown", MAGENTA), ("Backoff", BAD))
DS = {"type": "prometheus", "uid": "prometheus"}
SEL = 'namespace=~"$namespace",policy=~"$policy"'
POD = SEL + ',pod=~"$pod"'
panels, y = [], 0


def targets(queries):
    return [{"refId": chr(65 + i), "datasource": DS, "expr": q, "legendFormat": name} for i, (name, q, *_) in enumerate(queries)]


def add(kind, title, x, w, h, queries, unit, description, custom=None, options=None, **defaults):
    overrides = [{"matcher": {"id": "byName", "options": name}, "properties": [{"id": "color", "value": {"mode": "fixed", "fixedColor": c[0]}}]}
                 for name, _, *c in queries if c]
    panels.append({"id": len(panels) + 1, "type": kind, "title": title, "description": description, "datasource": DS,
                   "gridPos": {"x": x, "y": y, "w": w, "h": h}, "targets": targets(queries), "options": options or {},
                   "fieldConfig": {"defaults": {"unit": unit, "custom": custom or {}, **defaults}, "overrides": overrides}})


def line(title, x, w, queries, unit, description, h=8, step=False, **kw):
    add("timeseries", title, x, w, h, queries, unit, description,
        {"lineWidth": 2, "fillOpacity": 0, "showPoints": "never", "lineInterpolation": "stepAfter" if step else "linear", "spanNulls": 15000},
        {"legend": {"displayMode": "list", "placement": "bottom"}, "tooltip": {"mode": "multi", "sort": "desc"}}, min=0, **kw)


def stat(title, x, query, unit, description, steps=None, w=4, **kw):
    add("stat", title, x, w, 4, [("", query)], unit, description,
        options={"colorMode": "value" if steps else "none", "graphMode": "none", "reduceOptions": {"calcs": ["lastNotNull"]}},
        thresholds={"mode": "absolute", "steps": steps or [{"color": GRAY, "value": None}]}, **kw)


def row(title):
    global y
    panels.append({"id": len(panels) + 1, "type": "row", "title": title, "collapsed": False, "gridPos": {"x": 0, "y": y, "w": 24, "h": 1}, "panels": []})
    y += 1


def quantiles(metric):
    return [(f"p{round(q * 100)}", f"histogram_quantile({q}, sum by (le) (rate({metric}[$__rate_interval])))", c)
            for q, c in ((.5, BLUE), (.95, ORANGE), (.99, AQUA))]


zero_good = [{"color": GOOD, "value": None}, {"color": BAD, "value": 1}]
row("Now")
stat("Managed pods", 0, f"count(reclaim_container_request_bytes{{{SEL}}})", "none", "Pods with a tracked agent.")
stat("Memory saved", 4, f"sum(reclaim_container_original_request_bytes{{{SEL}}} - reclaim_container_request_bytes{{{SEL}}})", "bytes",
     "Original requests minus current requests. The sidecars' own requests are not deducted.")
stat("Average reduction", 8, f"1 - sum(avg_over_time(reclaim_container_request_bytes{{{SEL}}}[$__range])) / sum(avg_over_time(reclaim_container_original_request_bytes{{{SEL}}}[$__range]))",
     "percentunit", "Average over the selected time range.", decimals=1)
stat("Shrink success", 12, f'sum(increase(reclaim_resizes_total{{{SEL},direction="shrink",result="applied"}}[$__range])) / sum(increase(reclaim_resizes_total{{{SEL},direction="shrink"}}[$__range]))',
     "percentunit", "Applied by the kubelet, out of all attempts in the time range.",
     [{"color": BAD, "value": None}, {"color": WARN, "value": .95}, {"color": GOOD, "value": .99}], decimals=1)
stat("OOM kills", 16, f"sum(increase(reclaim_oom_kills_total{{{SEL}}}[$__range])) or vector(0)", "none", "In managed containers, in the time range.", zero_good, decimals=0)
stat("Restarts", 20, f"sum(increase(reclaim_restarts_total{{{SEL}}}[$__range])) or vector(0)", "none", "Of managed containers, for any reason, in the time range.", zero_good, decimals=0)
y += 4
row("Memory")
line("Memory of the selected pods", 0, 12, [
    ("Request", f"sum(reclaim_container_request_bytes{{{POD}}})", BLUE), ("Usage", f"sum(reclaim_container_usage_bytes{{{POD}}})", ORANGE),
    ("Limit", f"sum(reclaim_container_limit_bytes{{{POD}}})", GRAY)], "bytes",
     "The request should follow the usage down after a burst, and rise with the next one.", h=9, step=True)
line("Free pages the allocator holds", 12, 6, [("Reclaimable", f"sum(reclaim_container_reclaimable_bytes{{{POD}}})", AQUA)], "bytes",
     "Dirty and muzzy jemalloc pages. A purge gives these back to the kernel.", h=9)
line("Memory released by purges", 18, 6, [("Released", f"sum(increase(reclaim_freed_bytes_total{{{SEL}}}[1m]))", MAGENTA)], "bytes",
     "Fall in usage across purges, per minute.", h=9)
y += 9
line("Reserved: before and after", 0, 12, [("With Reclaim", f"sum(reclaim_container_request_bytes{{{SEL}}})", BLUE),
     ("Original", f"sum(reclaim_container_original_request_bytes{{{SEL}}})", GRAY)], "bytes", "Sum of memory requests.", step=True)
line("Savings so far", 12, 6, [("GiB-hours", f"sum(increase(reclaim_reserved_saved_byte_seconds_total{{{SEL}}}[$__range])) / 2^30 / 3600", BLUE)], "none",
     "Reserved memory saved, summed over the time range before each point.")
add("state-timeline", "Phase of each pod", 18, 6, 8, [("{{pod}}", " or ".join(
    f'max by (pod) (reclaim_pod_phase{{{POD},phase="{p}"}} * {i})' for i, (p, _) in enumerate(PHASES)))],
    "none", "Where each pod is in the cycle.", {"lineWidth": 0, "fillOpacity": 80},
    {"showValue": "never", "legend": {"displayMode": "list", "placement": "bottom"}},
    mappings=[{"type": "value", "options": {str(i): {"text": p, "color": c, "index": i} for i, (p, c) in enumerate(PHASES)}}])
y += 8
row("Resizes")
R = f"reclaim_resizes_total{{{SEL}"
line("Resizes per minute", 0, 8, [("Shrunk", f'sum(increase({R},direction="shrink",result="applied"}}[1m]))', BLUE),
     ("Grown", f'sum(increase({R},direction="grow",result="applied"}}[1m]))', ORANGE),
     ("Failed", f'sum(increase({R},result!="applied"}}[1m]))', BAD)], "none", "Finished resizes. Grown is emergency growth.")
line("Why resizes failed", 8, 8, [("{{direction}}: {{result}}", f'sum by (direction, result) (increase({R},result!="applied"}}[1m]))')], "none", "Failures per minute, by reason.")
line("Pods refused", 16, 8, [("{{reason}}", f"sum by (reason) (increase(reclaim_refusals_total{{{SEL}}}[$__range]))")], "none",
     "Pods Reclaim will not manage, by reason, over the time range before each point.")
y += 8
line("Resize duration", 0, 8, quantiles(f"reclaim_resize_duration_seconds_bucket{{{SEL}}}"), "s", "From the patch until the operator saw it applied. Limited by the sync period.")
line("Purge duration", 8, 8, quantiles(f"reclaim_purge_duration_seconds_bucket{{{SEL}}}"), "s", "Time jemalloc spent purging.")
line("Emergency growth", 16, 8, quantiles(f"reclaim_grow_patch_seconds_bucket{{{SEL}}}"), "s", "From the agent's pressure event until the API server accepted the growth.")
y += 8
row("Why it does what it does")
line("Needed and planned for", 0, 8, [("Needed", f"sum(reclaim_container_needed_bytes{{{POD}}})", ORANGE), ("Planned request", f"sum(reclaim_container_target_bytes{{{POD}}})", BLUE)],
     "bytes", "What a purge could not free, and the request the policy calls for. `reclaimctl explain` prints the reason for each pod's last change.", step=True)
line("Bursts predicted", 8, 4, [("In time", f'sum(increase(reclaim_predictions_total{{{SEL},result="right"}}[$__range]))', GOOD),
     ("Wrong", f'sum(increase(reclaim_predictions_total{{{SEL},result="wrong"}}[$__range]))', BAD)], "none", "Strategy Learned only, over the time range before each point. Mostly wrong predictions are no longer acted on.")
line("Held in broken-up pages", 12, 6, [("Fragmentation", f"sum(reclaim_container_fragmentation_bytes{{{POD}}})", MAGENTA)], "bytes",
     "Memory in pages that hold at least one allocation, beyond the allocations. A purge cannot free it.")
line("Reasons for growing memory", 18, 6, [("{{pod}}: {{cause}}", f'reclaim_growth_cause{{{POD},cause!~"Steady|Learning"}}')], "percentunit",
     "Strength of the evidence, not proof. PossibleLeak means that memory held in quiet moments keeps growing.", max=1)
y += 8
line("Objectives not met", 0, 12, [("{{policy}}: {{state}}", f'reclaim_guard_state{{{SEL},state!="Closed"}} == 1')], "none",
     "Policies with a guard. Open: the objective was missed. Blind: it cannot be read. Nothing shrinks in either case.", h=5, max=1)
line("Things that must not happen", 12, 12, [("Evictions", f"sum(increase(reclaim_evictions_total{{{SEL}}}[5m]))", BAD), ("Failed restores", f"sum(increase(reclaim_restore_failures_total{{{SEL}}}[5m]))", ORANGE)],
     "none", "Managed pods that the kubelet evicted, and original sizes that could not be put back, in the 5 minutes before each point.", h=5)
y += 5
row("Application")
line("Request latency", 0, 16, quantiles('loadgen_request_duration_seconds_bucket{kind="work"}'), "s", "Measured by the load generator from the scheduled send time. Demo only.")
line("Requests", 16, 8, [("Per second", 'sum(rate(loadgen_request_duration_seconds_count{kind="work"}[$__rate_interval]))', BLUE),
     ("Errors", "sum(rate(loadgen_errors_total[$__rate_interval]))", BAD)], "reqps", "Demo only.")
y += 8
row("Overhead and health")
CPU = 'rate(container_cpu_usage_seconds_total{container="%s"%s}[1m])'
line("CPU used by Reclaim", 0, 8, [("Sidecars", "sum(" + CPU % ("reclaim-agent", ',namespace=~"$namespace"') + ")", BLUE),
     ("Operator", "sum(" + CPU % ("operator", ',namespace="reclaim-system"') + ")", ORANGE),
     ("Shrinking (estimate)", f"sum(rate(reclaim_shrink_cpu_seconds_total{{{SEL}}}[5m]))", MAGENTA)], "none",
     "CPU cores, from the kubelet. Shrinking is used inside the services: the purges, and faulting the memory in again. Limit it with cpuBudgetPercent.")
line("Memory used by Reclaim", 8, 8, [("Sidecars", 'sum(container_memory_working_set_bytes{container="reclaim-agent",namespace=~"$namespace"})', BLUE),
     ("Operator", 'sum(container_memory_working_set_bytes{container="operator",namespace="reclaim-system"})', ORANGE)], "bytes", "Working set, from the kubelet.")
line("Agents that answer", 16, 4, [("Answering", f"sum(reclaim_agent_up{{{SEL}}})", GOOD), ("All", f"count(reclaim_agent_up{{{SEL}}})", GRAY)], "none", "Agents that answered recently, out of all.")
line("Errors", 20, 4, [("Agent calls", f"sum(rate(reclaim_agent_errors_total{{{SEL}}}[1m]))", BLUE),
     ("Reconciles", 'sum(rate(controller_runtime_reconcile_errors_total{controller="reclaimpolicy"}[1m]))', ORANGE)], "none", "Per second.")


def variable(name, label, query):
    return {"name": name, "label": label, "type": "query", "datasource": DS, "query": {"query": query, "refId": name}, "refresh": 2,
            "includeAll": True, "multi": True, "current": {"text": ["All"], "value": ["$__all"]}, "sort": 1}


OUT.write_text(json.dumps({
    "uid": "reclaim", "title": "Reclaim", "description": "Memory reclaimed from running C++ services", "schemaVersion": 41, "editable": True,
    "tags": ["reclaim"], "time": {"from": "now-15m", "to": "now"}, "refresh": "5s", "timezone": "browser",
    "templating": {"list": [variable("namespace", "Namespace", "label_values(reclaim_container_request_bytes, namespace)"),
                            variable("policy", "Policy", 'label_values(reclaim_container_request_bytes{namespace=~"$namespace"}, policy)'),
                            variable("pod", "Pod", 'label_values(reclaim_container_request_bytes{namespace=~"$namespace",policy=~"$policy"}, pod)')]},
    "panels": panels}, indent=1) + "\n")
print(f"wrote {OUT.name}: {sum(p['type'] != 'row' for p in panels)} panels")
