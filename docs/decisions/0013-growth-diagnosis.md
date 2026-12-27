# 0013: Say why memory grows, as evidence

## Context

A pod that grows and never shrinks may leak, may have a larger working set, or may only hold fragments. The operator already reads the numbers that tell them apart.

## Choice

Usage is split into what the application holds, fragments, free pages of the allocator, page cache, shared memory, kernel memory, and the rest. Each part is reduced to its lowest value per
interval, which removes bursts. A trend test (Mann-Kendall) says whether the lows rise by more than chance, and the median of all slopes (Theil-Sen) says how fast. Neighbouring lows resemble each other, which would make
chance look like a trend, so the test is corrected for that (Hamed-Rao).
The part that explains the most growth gives the cause. 64 intervals are kept and merged as the pod ages, so memory is constant.

The operator looks every 30 seconds, and in thousands of looks chance will show a trend sometimes. So growth is called a leak only if it goes on until the pod was watched twice as long as when it
first looked like one. Before that it is `Growing`.

Status, metrics and an event report a *possible* leak with a confidence. **Nothing is decided on it.** Reclaim does not restart or resize a pod because of a diagnosis.

## Limits

- Memory that wanders without a direction looks like a leak now and then: 62 of 100 simulated services did at some moment of a day. None was called one, because it did not last.
- The price is time: a real leak is named after twice the time it takes to see it. In the same tests 61 of 80 leaks were named and 19 were still `Growing` at the end.
- Growth below 10% of what the service held at the start is `Steady`, with a rate if there is a clear one.
- A daily rhythm looks like a leak all morning. So the confidence in a leak stays at or below 90% until a whole day was seen, and the alert needs more than 95%.
- A cache that fills slowly looks exactly like a leak until it is full.
- Confidence is the strength of the trend, not the chance that the cause is right.
- Holes between allocations are counted at the moment when the service holds least. Work fills them for an instant, and the lowest number of holes only said how busy the service was. That mistake hid real fragmentation in the first run on a cluster. A service that frees and rebuilds all its small objects again and again is still misnamed as `WorkingSet`: 2 of 3 in the [test](../performance.md#reasons-for-growing-memory).
- Rounding inside the allocator's size classes counts as held by the application: jemalloc does not report it without profiling.
- A leak smaller than the noise of the lows is not found.

## Alternatives

- **Heap profiling** finds the line of code but costs CPU and needs a different jemalloc build. It is the right next step after a hint from here.
- **A straight line fitted by least squares.** One burst at the end bends it. The two tests used here ignore outliers.
