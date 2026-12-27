# Progress

Updated 2026-12-25. Version 0.1.0-rc.1 is on GitHub. Everything in the changelog under *Unreleased* is newer and not published.

| Part | State |
|---|---|
| The plan in `docs/PLAN.md`, phases 0 to 6 | Done. The first hypothesis failed (`docs/decisions/0002`), the changed question passed (`0003`) |
| Prediction, node limits, guard for a service objective, reasons for growing memory | Built, off by default except the fixed node limit. Decisions 0009 to 0013 |
| Simulator | Built, and [compared with recorded runs](docs/simulation.md), including where it is wrong |
| Fault injection, several nodes, uninstalling and upgrading | Tested on kind |
| Reviews | Two rounds by ten AI reviewers, [findings and scores](docs/reviews.md) |
| Results | [performance.md](docs/performance.md). The table of goals in the README shows what was missed |

## Goals missed
- CPU under stress (goal under 2%), and with default timings not shown.
- At least 30% less reserved memory with default timings in every traffic pattern.
- No OOM kills with `limitPolicy: Follow`, which is why it is not the default.

## For the owner to decide
- A license. Without one nobody else may use the code.
- Whether to publish images and a release.
- How to say that an AI assistant helped to build this.
- Dependabot's two pull requests. The Kubernetes 0.38 one fails CI: controller-runtime 0.25 does not support it.

## Most useful next steps
1. A run of several days, to find slow leaks, and nodes on separate machines.
2. Real C++ services that use jemalloc, and real traffic. Redis is the only real program tested.
3. More pod sizes and limits for `maxNodeSavingsPercent`. Its default of 15 rests on [one test](docs/performance.md#limit-per-node).
4. Image scanning and signing, then published images, and a security review by people.
5. A better estimate for `cpuBudgetPercent`, which is too low ([decision 0007](docs/decisions/0007-cpu-budget.md)).
