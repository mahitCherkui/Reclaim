# 0005: Corrections after running the operator for real

Each of these was found by a test or a benchmark on a real cluster, not by reading the code.

| Found by | Problem | Choice | Tradeoff |
|---|---|---|---|
| Memory benchmark | jemalloc counts free pages the kernel never backed. Subtracting them put `needed` below what the application held (28 MiB with 67 MiB allocated) | `needed` is never below allocated bytes, as far as those are backed | Slightly larger targets on fragmented heaps |
| Memory benchmark | Two readings milliseconds apart made noise look like very steep growth, which kept requests high for a whole window | Growth is measured over at least 1 s | A real burst shorter than 1 s counts as slower. The watermark still catches it |
| e2e test | Switching `Fixed` to `Follow` left the limit where it was, and a growth could then have lowered it | Under `Follow` the operator steers max(request, limit) | None known |
| Review | Narrowing a policy's selector left pods small forever | Pods are restored from the policy's status, not from the selector. `containerName` cannot change | Status must list every changed pod, which caps a policy at about 2,000 pods |
| Security review | Any agent certificate was accepted as a client by other agents | The agent requires the common name `reclaim-operator` | A custom CA must issue that name |
| Reliability benchmark | A 3 s cooldown ran into the agent's 5 s purge limit and showed up as failed purges | The API rejects a cooldown under 5 s | None in practice; the default is 2 minutes |
| Reliability benchmark | A second, larger growth during a pending one was counted as a blocked growth | Only a refusal counts as blocked | None |
| VPA benchmark | metrics-server exits when its resolution equals its kubelet timeout | The benchmark sets both | None |
| Code review | A shrunk pod that a VPA or an older policy took over stayed small, and nothing grew it | Its original size is restored once, then forgotten | It is large until the new owner acts |
| Reliability benchmark | A container was OOM killed (kernel log), but Kubernetes reported only exit code 137, so its memory was not given back and the benchmark counted no kill | Exit code 137 is treated as an OOM kill | A SIGKILL for another reason, such as a failed liveness probe, also restores memory and counts in `reclaim_oom_kills_total` |
