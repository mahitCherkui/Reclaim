# 0009: A limit on what is freed per node

## Context

Reclaim lets the scheduler put more pods on a node. If all of them then need their original size at once, the node runs out of memory and the
kernel kills some ([measured](../performance.md#several-nodes)). Nothing bounded how far a node could be overfilled.

## Choice

`maxNodeSavingsPercent` in the chart: all policies together free at most that share of a node's allocatable memory.

The scheduler places a pod only while the requests on a node fit into its allocatable memory A. If original requests exceed current ones by at most
L, the original requests on the node add up to at most A + L, however many pods move in. So L is the most that can be missing when every pod needs its original size.

- A shrink claims its share before it starts, so two pods cannot take the same room. A growth gives it back.
- A new operator reads the shares of all policies from their status before its first shrink.
- A pod that may not free all it could frees what is left, if that is worth a shrink. Otherwise it says `NodeSavingsLimit`.
- If the node cannot be read, nothing more is freed there. Growth never depends on the limit.
- One setting for the cluster and not per policy, because policies share nodes.

## Result

It made losses [rare, not impossible](../performance.md#limit-per-node). It is on by default at 15: someone new to Reclaim is better off saving less than losing pods. The number
rests on one test with one pod size, and the right one depends on how many pods burst together. Our other benchmarks run without the limit, because they measure what Reclaim can free.

## Alternatives

- **Look at the node's real usage.** It is low exactly while pods are idle, which is when the overfilling happens.
- **Stop when the current requests are high.** After a shrink they are low until new pods arrive, and then it is too late.
- **Grow all pods back when the node gets tight.** The node has no room for that: this is the case that fails.

## Tradeoff

- Less is saved. The limit counts on every node, also where nobody would have moved in.
- The first pods to ask get the share. It is not divided fairly.
- It bounds the original *requests*. Pods that use more than they originally requested can still overfill a node, as they can without Reclaim.
- The operator may read nodes, which needs a ClusterRole.
