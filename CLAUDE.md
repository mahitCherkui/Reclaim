# Working in this repo

Reclaim shrinks the memory of running C++ services on Kubernetes: purge the allocator, verify usage, resize in place. The full plan is in `docs/PLAN.md`.

## Rules
- Never invent or estimate a result. Every number in the README or `results/` comes from a script here. Report bad results.
- Check docs or source for the pinned version before relying on Kubernetes, jemalloc, controller-runtime or gRPC behavior.
- Keep dependencies small: no Kafka, database, cloud provider, service mesh or ML.
- Write tests with each component. Small commits, clear messages, no AI co-author lines.
- Record important decisions in `docs/decisions/` (context, choice, tradeoff).

## Commands
`make help` lists everything. Linux C++ code is built and tested inside the `reclaim-dev` container; Go runs on the host. Needs Docker (cgroup v2), Go, kind, kubectl, Python 3.

## Pinned versions
See `versions.env`. Kubernetes 1.37, jemalloc 5.3.1.
