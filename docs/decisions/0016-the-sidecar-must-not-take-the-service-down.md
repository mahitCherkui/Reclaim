# 0016: The sidecar must not take the service down

**Context.** A reviewer pointed out that Kubernetes counts native sidecars for a pod's readiness. We measured it: with a request to the Service every 100 ms, three crashes of the agent made a healthy service unreachable
for 0.9, 13.8 and 27.6 seconds. The kubelet waits longer after each crash. Our fault tests had missed it, because their probe went to the pod and not through its Service. Missing certificates had the same effect, for as long as they were missing.

**Choice.** The container's first process only starts the agent and starts it again if it ends, after 1 second, then 2, up to 30. The agent waits for certificates that are not there yet. Only a wrong setup, no certificates configured at all, still ends the container, because
starting again would not cure it. Helm keeps the certificates when the chart is uninstalled, since pods that mount them could otherwise not start.

**Tradeoff.** Kubernetes no longer counts these restarts. The agent logs them, and the operator reports an agent that does not answer, with an alert. Rejected: a normal container instead of a sidecar, which counts in the same way,
and a readiness probe that always succeeds, which does not help while the container is not running.

**Checked by** `test/e2e/lifecycle.py`: the same three crashes, no container restart and no failed request. `cpp/tests/preload_integration_test.py` checks the restart and a clean stop.
