# Reviews

Ten AI reviewers read the code independently, each with one specialty. None had written any of it, and none saw another's report.
**They are language models, not people. A score is an opinion, not a certificate,** and no human expert has reviewed this project.
They were useful because they had to name a file, a line and a scenario, which we could check.

## Scores

| Specialty | Round 1 | Round 2 |
|---|---|---|
| Technical hiring | 81 | 83 |
| C++ systems | 77 | 84 |
| Kubernetes | 76 | 77 |
| Linux memory | 72 | 82 |
| Security | 72 | 77 |
| Performance | 72 | 77 |
| Reliability | 71 | 77 |
| Distributed systems | 71 | 74 |
| Production architecture | 66 | 76 |
| Algorithms | 64 | 74 |
| **Mean** | **72.2** | **78.1** |

## Round 1: what they found and what we did

**Fixed**

| Found | Now |
|---|---|
| A `window` of `0s` or a negative timeout was accepted and made the operator shrink without looking back | The API server checks every duration |
| Page cache raised the request, which then never fell | With `Fixed`, cache that the kernel can drop does not count |
| `Fixed` replaced the container's limit by `maxMemory`, which could raise it above what its owner had set | The limit is left alone, and requests never exceed it |
| Restoring stopped at the first pod that failed, and one stuck pod could hold up a policy's deletion | Every pod is tried, the failure is reported, and deletion gives up after a minute of trying |
| A growth that the API server refused was retried twice a second and reported nowhere | Growing wait, a reason in the status, a metric and an alert |
| Evictions were invisible, and shrinking went on under node memory pressure | Counted, with an alert. No shrinks under pressure |
| An OOM kill while no operator ran was missed | The restart count is saved and compared |
| A long purge blocked the thread that watches for bursts | A second thread, only for the purge |
| A service that closes all descriptors could make the library read or close the service's own files | Each descriptor is checked by its inode before use |
| Running out of descriptors made the library spin | It waits a second |
| Sidecars needed a restart after a certificate change | Both sides read new files |
| A sidecar could replace the library that the service loads | A separate volume, read-only for the service |
| The learned safety margin changed almost nothing and overrode the user's setting | **Removed** |
| The leak detector took noise that resembles its neighbours for a trend | Corrected test, and no high confidence before a whole day was seen |
| A new pod or a rollout could distort a node's learned limit | A pod counts only after it was watched for the whole history, and the result never falls below the fixed limit |
| One bad answer from Prometheus undid all savings, and no traffic counted as a failure | Two bad answers in a row, no traffic is fine, and the state survives restarts |
| The simulator compared `Learned` only with a slow default | Also with a short fixed wait, which gets most of the gain |
| The documented command to stop everything did not work across namespaces | One setting in the chart |
| Actions in CI were pinned by a tag that can move | Pinned by commit |

**Not done, and why**

| Suggested | Why not |
|---|---|
| Make growth conditional, so that an old leader that wakes up cannot write | Refused in round 1, because a refused growth hurts more than a repeated one. Round 2 showed that it could also shrink a pod, so it was done then |
| A benchmark that resizes without purging on default jemalloc | [Experiment 1](../results/phase1.md) measured that step alone, and `enforce-tuned` shows a resizer with nothing to purge |
| A network policy and authentication for metrics in the chart | Depends on the cluster. [Security](security.md) says what is exposed |
| Bind an agent's identity to its namespace | Needs one certificate per namespace. Planned together with cert-manager support |

## Round 2: what they found and what we did

The scores of round 2 were given **before** these fixes. New code brings new mistakes: several findings are about what round 1 added.

**Fixed**

| Found | Now |
|---|---|
| Changing a policy from `Observe` to `Enforce` could lose the original size if the operator died at the wrong moment | Saved before the first patch, with a test that stops exactly there |
| `Follow` on a container without a limit could not be undone, and could rise above the original limit | Refused, and capped |
| A growth sent by an old leader could make a pod smaller, and undoing a refused shrink could overwrite somebody else's change | Each patch [names what it expects to find](decisions/0014-fenced-resizes.md) |
| Giving memory back counted as done as soon as Kubernetes accepted it. On a full node the pod stayed small and nobody watched it any more | Done only when the kubelet has applied it |
| A refused restore was sent again without a pause | Growing wait |
| An administrator's change of the limit was reverted | With `Fixed` the limit is never sent |
| A daemon that forks and closes all descriptors lost the library for good | It waits, then opens its own again ([0015](decisions/0015-library-in-a-hostile-process.md)) |
| A fork in the middle of a purge left the child with memory that could never be purged | The fork waits for the purge |
| Files that could not be read counted as zero usage | An error, so nothing is decided on it |
| The leak detector looks every 30 seconds, so chance alone would raise an alarm sooner or later | A leak must persist until twice the time was seen |
| The learned node limit counted what pods need, not what they occupy | It counts what they occupy, and the simulator does too |
| The simulator's gain for the learned limit came from the ceiling, not from learning | A row with the ceiling alone, one without it, and more runs |
| Fault scenarios passed even if the service was killed, and "operator crash mid-resize" did not always hit the middle | They fail on any unexpected restart, kill or failed probe. The crash is certain to be in mid-cycle |
| No fault scenario covered `Follow` | Three do. The service was killed in all three when the check was first run |
| The alert for OOM kills missed the first one under a new operator | A rule for new counters, with a test |
| `helm rollback` in the runbook also undid the emergency stop | New steps |
| Kubernetes counts the sidecar for the pod's readiness, so its crash takes a healthy service out of its load balancer | Measured: up to 28 seconds. The agent now [restarts itself](decisions/0016-the-sidecar-must-not-take-the-service-down.md), and a test asks through the Service |
| Uninstalling deleted the certificates, after which injected pods could not start | They are kept, the documentation has the order, and a test does it |
| An operator on an old CRD waited in silence | It says so and goes on once the CRD is applied |
| The headline saving came from shortened timings, and the results with the default ones were further down | Both are in the table of goals, with the traffic where nothing is saved |
| p99 with default timings "met" its goal with ten purges in the whole run | Marked as not shown. A new test looks only at requests that overlap a purge |
| An owner could set a low request once and need no tool | Calculated from the measured usage, next to the results |
| "95% intervals" of five runs were simply their range | Called so |
| The simulator's kills with `Follow` depended on its time step and were never compared with a cluster | A finer step, a test that the step does not matter, and a comparison that shows how sensitive they are |
| The endurance test counted what the operator had done before it | Subtracted |
| The resume page said that a timed-out call never repeats its work | True only for a broken connection. Corrected |
| An https Prometheus could not be verified, and base images were not pinned | Fixed in the image and the chart |

**Not done, and why**

| Suggested | Why not |
|---|---|
| Subtract page cache in use as well, so that it never raises the request | Kubernetes counts it when it picks pods to evict. The status says when it is the reason |
| Correct the heap statistics of a service that forks, whose children share memory with it | The number that decides, the cgroup's usage, is right. Documented |
| Say at the top how much of this an AI assistant wrote | The owner's decision. The resume page says to be open about it |
| Separate the operator's waiting time from the API server's in growth requests | Not measured. The notes no longer claim where the time goes |
| Save the history of the learned node limit | A new operator falls back to the fixed limit, which is safe |

One finding was wrong in practice: files read repeatedly were expected to count as used. On the kernel here they do not until memory runs short,
which [configuration](configuration.md) now explains.
