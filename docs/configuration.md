# Configuration

## ReclaimPolicy

| Field | Default | Meaning |
|---|---|---|
| `selector` | required | Pods in the policy's namespace. An empty selector is rejected |
| `containerName` | required | The container to resize. Cannot be changed later |
| `mode` | `Observe` | `Observe` only reports. `Enforce` purges and resizes |
| `limitPolicy` | `Fixed` | `Fixed` moves the request only. `Follow` keeps limit = request. [Which one?](design.md#request-or-limit) |
| `minMemory`, `maxMemory` | required | Bounds for the request. With `Fixed`, `maxMemory` is also the limit |
| `headroomPercent` | 20 | Kept free above the highest need in the window |
| `growAtPercent` | 80 | Usage at this share of the request triggers growth |
| `minShrinkPercent` | 10 | Smaller reductions are not worth a resize |
| `window` | `5m` | How long a peak is remembered |
| `cooldown` | `2m` | Wait after any resize before the next shrink. At least `5s` |
| `resizeTimeout` | `60s` | A shrink not applied by then is undone |
| `agentTimeout` | `30s` | Silence after which a shrunk pod gets its memory back |
| `maxConcurrentShrinks` | 1 | Pods of this policy that may shrink at the same time |
| `agentPort` | 9443 | Port of the sidecar |

**Choosing a window.** Make it longer than the usual gap between bursts if you want to stay large between them, and shorter if you
want to shrink between them. A pod that shrinks and grows every few minutes costs API calls and gains little.

**`Follow`** needs more care: `headroomPercent: 50` or more, `growAtPercent: 60`, and bursts that build up over seconds.

## Sidecar (`reclaim-agentd`)

| Variable | Default | Meaning |
|---|---|---|
| `RECLAIM_TLS_DIR` | none | Directory with `ca.crt`, `tls.crt`, `tls.key` |
| `RECLAIM_CLIENT_NAME` | `reclaim-operator` | Common name the caller's certificate must have |
| `RECLAIM_INSECURE` | none | `1` turns TLS off. Tests only |
| `RECLAIM_LISTEN` | `0.0.0.0:9443` | Listen address |
| `RECLAIM_MIN_PURGE_INTERVAL_MS` | 5000 | Purges closer together are refused |

## Library (`libreclaim.so`)

| Variable | Default | Meaning |
|---|---|---|
| `LD_PRELOAD` | | Path to the library |
| `RECLAIM_SOCKET_DIR` | `/run/reclaim` | Where each process puts its socket |
| `RECLAIM_DISABLE` | none | `1` loads the library without starting it |

## Chart

See the comments in [values.yaml](../deploy/helm/reclaim/values.yaml).

## Metrics

All start with `reclaim_`. The ones to alert on:

| Metric | Alert when |
|---|---|
| `reclaim_oom_kills_total` | it increases |
| `reclaim_agent_up` | 0 for more than a few minutes |
| `reclaim_resizes_total{direction="grow",result!="applied"}` | it increases: the node has no room |
| `reclaim_resizes_total{direction="shrink",result!="applied"}` | it keeps increasing: see the `result` label |
| `controller_runtime_reconcile_errors_total` | it keeps increasing |

The full list with descriptions is in [metrics.go](../operator/internal/controller/metrics.go).
