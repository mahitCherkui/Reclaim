# Progress

Updated 2026-12-22 06:15 CST. All phases of `docs/PLAN.md` are done. Version 0.1.0-rc.1 is ready but not published.

| Phase | State |
|---|---|
| 0 Setup | Done |
| 1 Go/no-go | First hypothesis **NO-GO**, new question **GO** (`docs/decisions/0002`, `0003`) |
| 2 Library and agent | Done. Unit tests, ASan, UBSan, LSan, TSan, fuzzing |
| 3 Operator | Done. Unit, property, race and e2e tests |
| 4 Observability and demo | Done. `make demo` works from a fresh clone and a new cluster |
| 5 Benchmarks | Done. Results in `docs/performance.md`. Two goals missed: 29.8% less reserved memory (goal 30%), 6.0% more CPU (goal under 2%) |
| 6 CI, docs, release candidate | Done |

## For the owner to decide
- A license. Without one nobody else may use the code.
- Whether to publish images and a release.
- Dependabot's two pull requests. The Kubernetes 0.38 one fails CI: controller-runtime 0.25 does not support it.

## Most useful next steps
1. Less CPU: sample less often when nothing changes, and avoid full statistics on every heartbeat.
2. Compare with a reconfigured VPA for longer. It reserved less than Reclaim on tuned jemalloc. Is the sidecar worth it?
3. A cluster with several nodes and real traffic.
4. Image scanning and signing, then published images.

## Not done
Image scanning, amd64 benchmarks, more than one node, runs longer than 15 minutes on one set of pods, reviews of CAST AI, StormForge and Kubecost.
