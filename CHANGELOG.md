# Changelog

## Unreleased

New:

- `strategy: Learned`, off by default: shrinks when a pod's own past quiet periods say it pays, and grows shortly before a regular burst ([decision 0010](docs/decisions/0010-learned-strategy.md)).
- `nodeSavingsCeilingPercent`, off by default: the limit per node follows what its pods were seen to use together ([decision 0011](docs/decisions/0011-learned-node-limit.md)).
- `guard`: gives memory back and stops shrinking while a Prometheus query is above its maximum ([decision 0012](docs/decisions/0012-objective-guard.md)).
- The likely reason for growing memory in status, metrics and an event, such as a possible leak ([decision 0013](docs/decisions/0013-growth-diagnosis.md)).
- `reclaimctl simulate` and `reclaimctl explain`, and a [simulator](docs/simulation.md) that is checked against recorded runs.
- `make e2e-lifecycle` tests uninstalling, a forgotten CRD and a crashing sidecar on a real cluster.
- `paused: true` in the chart stops every shrink in the cluster.
- Four more alerts: possible leak, eviction, failed restore, unreadable objective.

Changed after [ten reviews](docs/reviews.md):

- **`limitPolicy: Fixed` leaves the container's limit alone.** It used to set it to `maxMemory`. A request never exceeds the original limit any more, and a container without a limit gets none.
- **Before upgrading from 0.1.0-rc.1, delete the policies** and create them again afterwards: the old version did not save what the new one needs to give a pod its exact size back.
- Each resize names the memory it expects to find and is refused if something else changed it ([decision 0014](docs/decisions/0014-fenced-resizes.md)). Giving memory back only counts once the kubelet has applied it.
- `Follow` never goes above the original limit and refuses containers without one.
- A leak is only named when the growth lasts. Before that the reason is `Growing`.
- `prometheusCA` in the chart, for a Prometheus with a private certificate authority. Base images are pinned by digest.
- The library makes a fork wait for a purge, reports files it cannot read instead of zeros, and survives a daemon that closes all descriptors right after forking ([decision 0015](docs/decisions/0015-library-in-a-hostile-process.md)).
- **A crashing agent no longer takes its service out of the load balancer.** Kubernetes counts the sidecar for the pod's readiness, so three crashes cost a healthy service up to 28 seconds each. The agent now restarts itself inside the container, and waits for missing certificates ([decision 0016](docs/decisions/0016-the-sidecar-must-not-take-the-service-down.md)).
- Uninstalling the chart keeps the certificates that injected pods need to start.
- An operator on an old CRD says so (`CRDOutdated`) and does not shrink. Before, `Follow` waited in silence.
- `inject` updates the image of a sidecar that is already there. The chart takes `imagePullSecrets` and refuses unknown values.
- Fragmentation in a busy service is recognized more often. It was taken for growing data, and in tests sometimes for a leak.
- With `Fixed`, page cache that the kernel can drop no longer keeps requests high or triggers growth.
- Durations are checked by the API server. A `window` of `0s` was accepted before.
- Pods scaled by an HPA on memory utilization are refused. Nothing shrinks on a node under memory pressure or in a container that swaps.
- Restoring pods goes on if one of them fails, and is reported. Rejected growth is reported and retried with a growing wait.
- An OOM kill while no operator ran is noticed afterwards.
- The library purges on a second thread, so a burst during a long purge is noticed. It also survives services that close all descriptors.
- Sidecar and operator use new certificates without a restart.
- The library is mounted read-only from its own volume. Run `inject` again on the original manifests to get this; pods injected before keep working.
- A policy manages at most 1,000 pods.
- The operator lists HorizontalPodAutoscalers, so **the role in the chart must be updated together with the image.**

Before that:

- `maxNodeSavingsPercent`: limits what is freed on one node, so that fewer pods are killed if all burst at once ([decision 0009](docs/decisions/0009-limit-per-node.md)). **On by default at 15**, which lowers savings and lets the operator read nodes. An upgrade with `--reuse-values` [does not turn it on](docs/installation.md#upgrade).
- `reclaimctl inject` adds the library and the sidecar to manifests, also as a Helm post-renderer ([decision 0008](docs/decisions/0008-inject-without-a-webhook.md)).
- Six Prometheus alerts with tests, a `PrometheusRule` in the chart (`metrics.prometheusRule`), and the metric `reclaim_growth_blocked`.
- **Changed default:** two operator replicas on different nodes, with a disruption budget.
- Fixed: the chart's `ServiceMonitor` replaced the labels that name the managed pod with those of the operator.
- `make e2e-nodes` tests several nodes: scheduling into freed room, drains, a lost node and overfilled nodes.
- `cpuBudgetPercent`: spaces shrinks by their estimated CPU cost. It lowers the cost but does not hold it to the number given ([decision 0007](docs/decisions/0007-cpu-budget.md)).
- `paused` in the policy and the pod annotation `reclaim.dev/paused`: no new shrinks, growth goes on.
- `reclaimctl status`: size, saving and reason for waiting of every pod; with `Observe`, what could be saved.
- New metric `reclaim_shrink_cpu_seconds_total`, also on the dashboard.
- Watching costs less CPU, and with `Fixed` a pod grows only as far as it needs ([decision 0006](docs/decisions/0006-cheaper-watching-and-tighter-growth.md)).
- `make install` now updates the CRD of an existing installation. Upgrading with Helm needs the [same step](docs/installation.md#upgrade).
- Benchmarks refuse a run during which the computer slept or the operator restarted.

## 0.1.0-rc.1 (not published)

First release candidate.

- `libreclaim.so`: reads jemalloc and cgroup statistics and purges on request, inside an unmodified service.
- `reclaim-agentd`: sidecar with mutual TLS, idempotent purges and a pressure stream.
- `reclaim-operator`: `ReclaimPolicy` with `Observe` and `Enforce`, `Fixed` and `Follow`; restores pods when a policy is deleted.
- Helm chart, Grafana dashboard, `reclaimctl`, one-command demo.

Known limits are in [production readiness](docs/production-readiness.md). The API is `v1alpha1` and may change.
