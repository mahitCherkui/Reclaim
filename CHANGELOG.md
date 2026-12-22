# Changelog

## 0.1.0-rc.1 (not published)

First release candidate.

- `libreclaim.so`: reads jemalloc and cgroup statistics and purges on request, inside an unmodified service.
- `reclaim-agentd`: sidecar with mutual TLS, idempotent purges and a pressure stream.
- `reclaim-operator`: `ReclaimPolicy` with `Observe` and `Enforce`, `Fixed` and `Follow`; restores pods when a policy is deleted.
- Helm chart, Grafana dashboard, `reclaimctl`, one-command demo.

Known limits are in [production readiness](docs/production-readiness.md). The API is `v1alpha1` and may change.
