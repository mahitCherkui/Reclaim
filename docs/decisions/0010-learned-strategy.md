# 0010: Learn when to shrink

## Context

`Reactive` waits a whole `window` before each shrink. That is a guess: a window treats a pause between two requests like the start of a night.

## Choice

`strategy: Learned`, off by default. It learns from each pod's own past and uses no model that has to be trained.

**When to shrink: ski rental.** Keeping memory costs rent while the quiet period lasts. Giving it back has a fixed price, because the next burst must fault it in
again. `breakEven` is that price, in seconds of rent. For each of 100 sizes (15% apart) the operator remembers how long the last 64 quiet periods below it lasted.
Given those that lasted at least as long as the present one, it computes the wait with the lowest expected cost, and shrinks when that wait is zero.
With fewer than 4 comparable periods it waits for the window, exactly like `Reactive`.

**Growing ahead.** If at least half of the comparable quiet periods ended within the next few seconds, the request grows first. Each growth ahead is scored.
While fewer than half of the last 8 were right, predictions are recorded but not acted on.

| | Time per reading | Memory per pod |
|---|---|---|
| Quiet periods | O(100), plus sorting up to 64 numbers per size when a shrink is considered | up to 30 KiB, only for sizes that were seen |

## Result

Measured on a cluster: [performance](../performance.md#learned-strategy). In a model over eight hours and ten kinds of traffic: [simulation](../simulation.md).

## Failure cases

- **Random bursts cannot be foreseen.** The timing still helps there, growing ahead does not.
- **A changed rhythm** is misjudged until old periods are forgotten. It then shrinks more often than it should. Nothing worse happens: growth does not depend on what was learned.
- **Quiet periods only slightly longer than `breakEven`** save little and cost CPU. The CPU budget still applies.
- **After an operator restart** learning starts again, because this memory is not saved. Until then it behaves like `Reactive`.
- **With `limitPolicy: Follow`** only growing ahead is used. Smaller sizes would mean more OOM kills.

## Alternatives

- **A learned safety margin (newsvendor).** Built, reviewed and removed. It chose among margins from 8% to 50% by their past cost. In the simulator it changed almost nothing, and it silently overrode the `headroomPercent` that a user had set.
- **Simply waiting 2 minutes.** Nearly as good on memory for most traffic in the [simulation](../simulation.md). What learning adds is fewer resizes and the growth ahead, not a much smaller reservation. That is why it stays off by default.
- **Exponential averages and quantile sketches**, as in the Vertical Pod Autoscaler and Autopilot. They forget the order of events, and the length of quiet periods is what the decision depends on.
- **Seasonal forecasts and learned models.** They need days of data and are hard to explain. The project avoids machine learning.
- **Always waiting for `breakEven`.** It is never worse than twice the optimum without any knowledge, but it ignores what the service has shown.
- **Purging only as much as the new size needs.** Built in the simulator and rejected: it saves little faulting and keeps more memory. See [simulation](../simulation.md#tried-and-not-built).
- **Conformal prediction, change point detection.** The ring of 64 already forgets, and the score already stops bad predictions. Nothing showed a need for more.

## Tradeoff

A second strategy to understand and test. It decides nothing that `Reactive` would not also decide at some point: only the moment differs, and every
safety rule stays in force (verification, limits, budgets, the node limit).
