#!/usr/bin/env python3
"""Writes results/phase1.md from results/exp1.json and results/exp2.json.

The decision rules below were committed before the experiments ran in full.
"Clearly" is defined as: the medians differ by at least 20% AND the two sets of
runs do not overlap (every run of one is better than every run of the other).
"""
import json

from common import MIB, RESULTS, med, spread

CLEAR = 0.20
SIMILAR_MIB = 0.20  # Held memory within 20% (or 16 MiB) counts as similar savings.


def exp2_metrics(run):
    s = run["result"]["samples"]
    first, last = s[0]["stats"], s[-1]["stats"]
    cpu = lambda x: x["cpu_user_us"] + x["cpu_sys_us"]
    held = [max(0, x["stats"]["cgroup_current"] - x["stats"]["allocated"]) / MIB for x in s]
    return dict(
        held=sum(held) / len(held),
        cpu=(cpu(last) - cpu(first)) / 1e6,
        faults=(last["minor_faults"] - first["minor_faults"]) / 1000,
        p50=run["result"]["work"]["p50_us"] / 1000,
        p99=run["result"]["work"]["p99_us"] / 1000,
        burst=run["result"]["burst"]["p50_us"] / 1000,
        errors=sum(run["result"]["errors"].values()),
    )


def clearly_less(a, b):
    return bool(a) and bool(b) and med(a) <= (1 - CLEAR) * med(b) and max(a) < min(b)


def main():
    e1 = json.loads((RESULTS / "exp1.json").read_text())
    e2 = json.loads((RESULTS / "exp2.json").read_text())
    p1, p2, env = e1["parameters"], e2["parameters"], e2["environment"]
    out = []
    w = out.append

    # Experiment 1
    how = {"A": ("cgroup directly", "no"), "B": ("cgroup directly", "yes"),
           "C": ("Kubernetes resize", "no"), "D": ("Kubernetes resize", "yes")}
    rows, rate = [], {}
    for case in "ABCD":
        runs = [r for r in e1["runs"] if r["case"] == case]
        ok = [r for r in runs if r["outcome"] == "applied"]
        rate[case] = len(ok) / len(runs)
        others = sorted({r["outcome"] for r in runs} - {"applied"})
        detail = ", ".join(f"{sum(r['outcome'] == o for r in runs)} {o}" for o in others) or "none"
        restarts = [r["restarts"] for r in runs if r["restarts"] is not None]
        rows.append(f"| {case} | {how[case][0]} | {how[case][1]} | {len(ok)}/{len(runs)} | {detail} | "
                    f"{spread([r['before']['cgroup_current'] / MIB for r in runs], '{:.0f}')} | "
                    f"{spread([r['seconds'] * 1000 for r in ok], '{:.0f}')} | "
                    f"{sum(restarts) if restarts else 'n/a'} |")

    # Experiment 2
    configs = list(p2["configs"])
    tuned = [c for c in configs if c.startswith("tuned")]
    data = {}
    for r in e2["runs"]:
        m = exp2_metrics(r)
        for k, v in m.items():
            data.setdefault((r["pattern"], r["config"], k), []).append(v)
    tables, verdicts, wins = [], [], []
    for pattern in ("sparse", "train"):
        tables.append(f"\n**{pattern}**\n")
        tables.append("| Allocator | Held memory, MiB | CPU, s | Page faults, k | /work p50, ms | /work p99, ms | Burst p50, ms | Errors |")
        tables.append("|---|---|---|---|---|---|---|---|")
        for c in configs:
            g = lambda k: data[pattern, c, k]
            tables.append(f"| {c} | {spread(g('held'), '{:.0f}')} | {spread(g('cpu'), '{:.2f}')} | "
                          f"{spread(g('faults'), '{:.0f}')} | {spread(g('p50'), '{:.2f}')} | "
                          f"{spread(g('p99'), '{:.2f}')} | {spread(g('burst'), '{:.0f}')} | {sum(g('errors'))} |")
        mine = lambda k: data[pattern, "purge-on-demand", k]
        for t in tuned:
            theirs = lambda k: data[pattern, t, k]
            less_mem = clearly_less(mine("held"), theirs("held"))
            similar = med(mine("held")) - med(theirs("held")) <= max(16, SIMILAR_MIB * med(theirs("held")))
            cheaper = [n for k, n in (("cpu", "CPU"), ("p99", "p99")) if clearly_less(mine(k), theirs(k))]
            win = less_mem or (similar and bool(cheaper))
            wins.append((pattern, t, win))
            why = []
            if less_mem:
                why.append("clearly less held memory")
            if similar and cheaper:
                why.append("similar or better memory with clearly less " + " and ".join(cheaper))
            if not win:
                why.append(f"held {med(mine('held')):.0f} vs {med(theirs('held')):.0f} MiB, "
                           f"CPU {med(mine('cpu')):.2f} vs {med(theirs('cpu')):.2f} s, "
                           f"p99 {med(mine('p99')):.2f} vs {med(theirs('p99')):.2f} ms")
            verdicts.append(f"- {pattern}, against {t}: {'**passes**' if win else 'does not pass'} ({'; '.join(why)})")

    go1 = rate["D"] >= 0.95 and rate["C"] < 0.5
    beaten = {p: all(win for q, _, win in wins if q == p) for p in ("sparse", "train")}
    go2 = any(beaten.values())
    w("# Phase 1: does the idea work?\n")
    w(f"**Decision: {'GO' if go1 and go2 else 'NO-GO'}.** "
      f"Criterion 1 {'passes' if go1 else 'fails'}. Criterion 2 "
      + (f"passes for: {', '.join(p for p in beaten if beaten[p])}." if go2 else "fails.") + "\n")
    w("Generated by `experiments/report_phase1.py`. Values are median [min-max] over runs.\n")
    w("## Experiment 1: order of operations\n")
    w(f"A service with {p1['live_mb']} MiB live allocates {p1['burst_mb']} MiB, frees it, then its limit is "
      f"lowered from {p1['start_mb']} to {p1['target_mb']} MiB. A resize not applied after {p1['stuck_s']} s counts as stuck.\n")
    w("| Case | Limit lowered via | Purge first | Applied | Otherwise | Usage before, MiB | Time to apply, ms | Restarts |")
    w("|---|---|---|---|---|---|---|---|")
    out.extend(rows)
    messages = {c["message"] for r in e1["runs"] for c in r.get("conditions") or [] if c.get("message")}
    if messages:
        w(f"\nKubelet message on a stuck resize, for example: `{sorted(messages)[0]}`\n")
    w(f"Criterion 1: D applied in at least 95% of runs ({rate['D']:.0%}) and C in fewer than half ({rate['C']:.0%}).\n")
    w("## Experiment 2: against tuned jemalloc\n")
    w(f"{p2['reps']} runs per cell, {p2['duration_s']} s each, 100 /work requests per second, {p2['burst_mb']} MiB bursts. "
      "`sparse` is one burst every 15 s with a purge after each. `train` is a burst every 2 s for 30 s, then quiet, with one purge. "
      "Held memory is `memory.current` minus jemalloc's live bytes, averaged over the run.")
    out.extend(tables)
    w("\nCriterion 2, for each tuned setting. \"Clearly\" means medians at least 20% apart and no overlap between runs. "
      "It passes for a pattern only if purge-on-demand passes against every tuned setting there:\n")
    out.extend(verdicts)
    w("\n## Environment\n")
    w(f"{env.get('host_cpu', env['host'])}, Linux {env['vm_kernel']} VM with {env['vm_cpus']} CPUs and "
      f"{env['vm_memory_bytes'] / 2**30:.1f} GiB, Docker {env['docker']}, {env['versions']['KIND_NODE_IMAGE'].split('@')[0]}, "
      f"jemalloc {env['versions']['JEMALLOC_VERSION']}, commit `{env['git_commit'][:12]}`. "
      "One laptop, one VM: treat absolute times as indicative.")
    (RESULTS / "phase1.md").write_text("\n".join(out) + "\n")
    print(out[2])


if __name__ == "__main__":
    main()
