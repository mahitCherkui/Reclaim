# 0012: Stop when a service misses its objective

## Context

Nobody wants to save memory while users wait. But latency has many causes, and it is noisy: two identical services in our own benchmark differed by more at p99 than Reclaim ever added.

## Choice

`guard` in the policy: a PromQL query and the most it may return. The operator asks every 15 s, in the background, so a slow Prometheus holds up nothing.
It is a circuit breaker, not a controller. Its state is saved in the policy's status and survives a restart of the operator.

| Answer | Effect |
|---|---|
| Within the objective | Nothing changes |
| Above it twice in a row | Pods get their original size back and nothing shrinks for 5 minutes. A repeated miss doubles that, up to 2 hours |
| None, several, or an error | No new shrinks. Growth is never blocked |
| `NaN`, as a quantile without traffic gives | Counts as met: nobody is waiting |

The Prometheus address belongs to the operator (`prometheusURL` in the chart), so a policy cannot send the operator to another server.

## Alternatives

- **Tune the size until p99 is 5% worse.** It would chase noise and swing back and forth.
- **Compare with a control group.** Few services have one, and it costs what Reclaim saves.
- **Prometheus alerts as input.** They work for people, but a second path into the operator would be needed.

## Tradeoff

- Whoever may write policies can learn single numbers from that Prometheus by trying queries. [Security](../security.md) says so.
- The breaker cannot know that Reclaim caused the miss. Giving memory back is harmless when it did not.
