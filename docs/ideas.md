# Ideas considered

What could make Reclaim better, what others already do, and what we decided. Scores are our own judgment from 1 (low) to 5 (high), made before building.
**Effort** counts against an idea, everything else for it.

| # | Idea | Use | New | Effort | Already exists? | Decision |
|---|---|---|---|---|---|---|
| 1 | Learn from past quiet periods when a shrink pays (ski rental) | 5 | 4 | 3 | Ski rental with known averages is [old theory](https://doi.org/10.1007/3-540-36136-7_42). We found no autoscaler that uses it for memory requests | **Built**: [0010](decisions/0010-learned-strategy.md) |
| 2 | Learn the headroom from each pod's volatility | 4 | 2 | 2 | [Autopilot](https://doi.org/10.1145/3342195.3387524) picks among many recommenders by cost, on a longer time scale | **Built, then removed**: it changed almost nothing and overrode the user's setting (0010) |
| 3 | Grow shortly before a regular burst, and stop when predictions fail | 3 | 3 | 3 | Predictive scaling of replicas is common; for in-place memory we found none | **Built**: 0010 |
| 4 | Limit what a node gives away by what its pods use together | 5 | 3 | 3 | [Peak prediction for overcommit](https://doi.org/10.1145/3447786.3456259) at Google, inside the scheduler | **Built**, off by default: [0011](decisions/0011-learned-node-limit.md) |
| 5 | Stop when a service misses its latency objective | 4 | 2 | 2 | Common for rollouts; not in the Vertical Pod Autoscaler | **Built** as a circuit breaker: [0012](decisions/0012-objective-guard.md) |
| 6 | Tell leaks from fragments, caches and warm-up | 4 | 3 | 3 | Leak detectors look at [allocations](https://doi.org/10.1145/1037187.1024412) and cost CPU | **Built** as a hint, never as a decision: [0013](decisions/0013-growth-diagnosis.md) |
| 7 | Simulator that runs the real decision code | 5 | 2 | 4 | Autopilot and the overcommit work used simulators; ours can be run by users | **Built**: [simulation](simulation.md) |
| 8 | Answer "what if?" for a pod's own past | 4 | 3 | 2 | The Vertical Pod Autoscaler recommends but does not compare | **Built**: `reclaimctl simulate` |
| 9 | Explain each decision from recorded evidence | 4 | 2 | 1 | Events exist everywhere, reasons rarely | **Built**: `reclaimctl explain`, status |
| 10 | Purge only what the new size needs | 3 | 2 | 3 | jemalloc decays gradually by itself | **Rejected** after simulation: [little saved](simulation.md#tried-and-not-built) |
| 11 | Purge arena by arena, in small steps | 2 | 2 | 3 | jemalloc offers it per arena | **Rejected**: the work follows the bytes freed, and purges already run on a thread of their own |
| 12 | Tune the size until p99 is slightly worse | 3 | 3 | 4 | Autopilot tunes by cost, not latency | **Rejected**: p99 differs more between identical runs than the change to be detected |
| 13 | Share a node's memory fairly, or by priority | 2 | 2 | 4 | Dominant resource fairness and others | **Rejected**: it changes who frees memory, not how much |
| 14 | Use kernel pressure (PSI) to decide | 3 | 1 | 3 | [Senpai/TMO](https://doi.org/10.1145/3503222.3507731) does this with swap | **Not built**: without swap, pressure shows up only when the limit is close, which is too late for a fixed one |
| 15 | Move cold pages to swap or compressed memory | 4 | 1 | 5 | TMO, [far memory](https://doi.org/10.1145/3297858.3304053) | **Out of scope**: needs node changes, and Kubernetes nodes often have no swap |
| 16 | Support TCMalloc and mimalloc | 4 | 2 | 4 | Both can release memory on request | **Later**: the protocol allows it, each needs its own tests |
| 17 | Machine learning forecast of demand | 2 | 1 | 5 | [Lifetime prediction](https://doi.org/10.1145/3373376.3378525), Autopilot | **Rejected**: hard to explain, needs training data, against the project's rules |
| 18 | Coordinate several operators by sharding policies | 2 | 1 | 5 | Common pattern | **Rejected**: one leader handled every scale we could test |

**Common to most of what exists:** it changes a number in Kubernetes and hopes that usage follows, or it frees memory and does not tell the scheduler. Reclaim does both and checks in between.
Prior work was read at its source where a link is given. "We found none" means only that.
