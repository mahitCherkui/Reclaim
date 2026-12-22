# Progress

Updated 2026-12-22 01:50 CST. Resume from "Next".

| Phase | State |
|---|---|
| 0 Setup | Done. `make check-resize` passes: resized both ways, 0 restarts |
| 1 Go/no-go | Exp 1 done (A 20/20 killed, B 20/20 applied, C 20/20 stuck, D 20/20 applied). Exp 2 running |
| Research | `docs/competitive-analysis.md`. CAST AI, StormForge and Kubecost not reviewed |
| 2-6 | Not started; wait for the Phase 1 decision |

## Next
1. `make phase1-report`, read the decision, commit raw results.
2. If GO: `libreclaim`, then `reclaim-agentd`.

## Known issues and findings
- jemalloc pages are 64 KiB on arm64 (`docs/decisions/0001`).
- The kubelet checks raw usage including page cache, and pod-level usage when every container has a limit.
