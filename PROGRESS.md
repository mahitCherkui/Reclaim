# Progress

Updated 2026-12-22 03:55 CST. Resume from "Next".

| Phase | State |
|---|---|
| 0 Setup | Done. `make check-resize` passes |
| 1 Go/no-go | First hypothesis **NO-GO**, new question **GO** (`results/phase1.md`, `docs/decisions/0002`, `0003`) |
| 2 Library and agent | Done. Unit tests, ASan, UBSan, LSan, TSan, fuzzing |
| 3 Operator | Done. Unit, property, race and e2e tests |
| 4 Observability and demo | Done. `make demo` |
| 5 Benchmarks | Running from a clean checkout of `462fd37` in `.tmp/bench-tree` |
| 6 CI, docs, release candidate | CI green on `main`. Docs written, results still to be filled in |

## Next
1. Copy `results/bench-*.json` from `.tmp/bench-tree`, run `make report`, write `docs/performance-notes.md`.
2. Rerun every test and e2e on the final code. New dashboard screenshot.
3. `docs/resume-achievements.md`, final audit.

## Known issues and findings
- jemalloc pages are 64 KiB on arm64 (`docs/decisions/0001`).
- The kubelet checks raw usage including page cache.
- Kubernetes libraries stay at 0.37 until controller-runtime supports 0.38. Dependabot's pull request for it fails CI.
- No LICENSE yet: the owner has to choose one.
- Not done: container image scanning, amd64 benchmarks, more than one node, CAST AI, StormForge and Kubecost review.
