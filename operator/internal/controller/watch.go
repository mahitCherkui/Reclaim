package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/agent"
)

// watch follows the agent's usage stream for the pod's lifetime and grows on demand.
func (t *tracker) watch(ctx context.Context) {
	wait := watchRetry
	for ctx.Err() == nil {
		err := t.watchOnce(ctx)
		if err == nil {
			wait = watchRetry
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		// The API server refused a growth, for example because of a quota. Asking twice a second will not
		// change that. An agent that is away may be back any moment.
		if errors.Is(err, errRejected) {
			wait = min(2*wait, watchRetryMax)
		} else {
			wait = watchRetry
		}
	}
}

func (t *tracker) watchOnce(ctx context.Context) error {
	c, err := t.connect()
	if err != nil {
		return err
	}
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	t.mu.Lock()
	t.rewatch = cancel
	size := t.size()
	watermark := int64(0)
	interval := followInterval
	fixed := t.fixed()
	if fixed {
		interval = fixedInterval
	}
	if bounds := t.config().Bounds; t.mayResize() && size < bounds.Max {
		watermark = bounds.Watermark(size)
	}
	t.mu.Unlock()

	var failed error
	err = c.Watch(watchCtx, agent.Watch{Watermark: watermark, Interval: interval, WorkingSet: fixed}, func(e agent.Event) {
		if e.Current <= 0 {
			return // Unreadable cgroup files. Asking for statistics reports that as an error.
		}
		start := t.r.Now()
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.stopped {
			return
		}
		previous, previousAt := t.used, t.lastSeen
		t.seen(e.Current, e.InactiveFile, e.Swap, e.OOMKills, start)
		// Once a second: often enough to catch short bursts. An agent that sends more is broken or hostile.
		if e.Heap != nil && (e.Above || start.Sub(t.pushedAt) >= heartbeat/4) {
			t.advisor.Add(start, e.Heap.Needed())
			t.stats.Usage, t.statsAt, t.pushedAt = *e.Heap, start, start
			t.noteUse(start)
			t.record(start, *e.Heap)
			if t.mayResize() && !e.Above && watchCtx.Err() == nil {
				t.growAhead(ctx, start)
			}
		}
		if !e.Above || !t.mayResize() || watchCtx.Err() != nil {
			return
		}
		// Usage counts pages a purge could free, but asking would take time the pod may not have.
		t.advisor.Add(start, t.used)
		rate := 0.0
		if dt := start.Sub(previousAt).Seconds(); dt > 0 && t.used > previous {
			rate = float64(t.used-previous) / dt
		}
		current := t.size()
		if !t.grow(ctx, current, t.growTarget(current, t.used, rate), "Pressure",
			fmt.Sprintf("usage reached %d MiB, past the mark at %d MiB", t.used>>20, watermark>>20)) {
			failed = errRejected
			cancel()
			return
		}
		mGrowSeconds.WithLabelValues(t.policy.Namespace, t.policy.Name).Observe(t.r.Now().Sub(start).Seconds())
	})
	if failed != nil {
		return failed
	}
	if watchCtx.Err() != nil {
		return nil // Restarted on purpose.
	}
	mAgentErrors.WithLabelValues(t.policy.Namespace, t.policy.Name, "watch").Inc()
	return err
}
