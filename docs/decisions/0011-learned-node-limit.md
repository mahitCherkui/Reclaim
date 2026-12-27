# 0011: Let the node limit follow what pods use together

## Context

The [limit per node](0009-limit-per-node.md) is one number for every node. It is too strict where pods burst at different times and rests on one test.

## Choice

With `nodeSavingsCeilingPercent` above zero, the operator records the highest *joint* use of the managed pods on each node over `nodeHistory` (24 h).
Use is what the pods occupy, free pages of the allocator included: those are only given back by a purge, not in a burst.
Policies may free what the pods were never seen to use at the same moment, less a margin: 10% or two standard deviations of the peaks, whichever is larger.
The ceiling still applies, and the result is never below the fixed limit. That one alone applies until a whole history was seen, and a new pod's original
request only counts once the pod itself was watched that long.

Why that is enough if the past repeats: let A be what the node can allocate, O the original requests, P the highest joint use and F what is freed. The pods that move
in request at most A - (O - F). If they use all of it while the others repeat P, the node needs P + A - O + F. That fits as long as F <= O - P.

## Limits

- **A joint burst that never happened before is not foreseen**, and one that is longer ago than the history is forgotten. The [simulation](../simulation.md#how-many-pods-fit-on-a-node) shows both. That is why it is off by default.
- Only managed pods are seen. Pods without a policy count with their requests, as for the scheduler.
- The history is not saved. A new operator falls back to the fixed limit for `nodeHistory`.

## Alternatives

- **Add up each pod's own peak.** That is safe and frees almost nothing, because each pod's peak is close to its original size.
- **Fairness, priorities or a knapsack over pods.** They change who frees memory, not how much a node may free, so they cannot fit one more pod. The latency-sensitive
  service gets a stricter policy or a guard instead.
- **Stop all pods on a node from shrinking together.** `maxConcurrentShrinks` already spreads the CPU cost. The danger is growing together, which this limit is about.
