package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
	"github.com/mahitCherkui/reclaim/operator/internal/agent"
	"github.com/mahitCherkui/reclaim/operator/internal/machine"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

const (
	backoffBase = 10 * time.Second
	backoffMax  = 10 * time.Minute
	watchRetry  = 500 * time.Millisecond
	// Assumed time from a burst to a larger limit until real growths have been measured.
	initialReaction = time.Second
)

// tracker is the in-memory side of one managed pod. Two goroutines use it: the reconciler,
// which shrinks, and watch, which grows. mu is never held across a call to an agent, so a slow
// purge cannot delay a growth. It is held across resize patches, which orders them.
type tracker struct {
	r      *Reconciler
	policy types.NamespacedName

	mu       sync.Mutex
	pod      *corev1.Pod // newest version seen or returned by a patch
	spec     reclaimv1.ReclaimPolicySpec
	state    machine.State
	history  *policy.History
	stats    agent.Stats
	statsAt  time.Time
	lastSeen time.Time // last word from the agent
	usage    int64     // most recent, from a watch or a full reading
	oomKills int64
	origReq  int64
	origLim  int64
	reaction time.Duration
	resizeAt time.Time // when the pending resize was patched; zero if none
	savedAt  time.Time
	restarts int32
	client   agent.Client
	addr     string

	refusal string
	cancel  context.CancelFunc
	rewatch context.CancelFunc // restarts the watch with a new watermark
}

func (t *tracker) config() machine.Config {
	return machine.Config{
		Bounds: policy.Bounds{
			Min: t.spec.MinMemory.Value(), Max: t.spec.MaxMemory.Value(),
			HeadroomPercent: int64(t.spec.HeadroomPercent), MinShrinkPercent: int64(t.spec.MinShrinkPercent),
			GrowAtPercent: int64(t.spec.GrowAtPercent),
		},
		Cooldown: t.spec.Cooldown.Duration, ResizeTimeout: t.spec.ResizeTimeout.Duration,
		BackoffBase: backoffBase, BackoffMax: backoffMax,
	}
}

func (t *tracker) enforcing() bool { return t.spec.Mode == reclaimv1.ModeEnforce }

func (t *tracker) memory() (request, limit int64) {
	c := findContainer(t.pod, t.spec.ContainerName)
	if c == nil {
		return 0, 0
	}
	return memoryOf(c.Resources)
}

// size is the amount the controller steers: the request, or with Follow the limit, which the
// request then equals. The two can differ right after a policy switches to Follow.
func (t *tracker) size() int64 { return t.sizeOf(t.memory()) }

func (t *tracker) originalSize() int64 { return t.sizeOf(t.origReq, t.origLim) }

func (t *tracker) sizeOf(request, limit int64) int64 {
	if t.spec.LimitPolicy == reclaimv1.LimitFollow {
		return max(request, limit)
	}
	return request
}

// observe accepts a pod from the cache unless a patch of ours has already returned a newer one.
func (t *tracker) observe(pod *corev1.Pod) {
	if pod.Generation >= t.pod.Generation {
		t.pod = pod
	}
}

// connect returns a client for the pod's current address.
func (t *tracker) connect() (agent.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pod.Status.PodIP == "" {
		return nil, errors.New("pod has no IP address yet")
	}
	addr := net.JoinHostPort(t.pod.Status.PodIP, strconv.Itoa(int(t.spec.AgentPort)))
	if t.client != nil && t.addr == addr {
		return t.client, nil
	}
	if t.client != nil {
		_ = t.client.Close()
		t.client = nil
	}
	c, err := t.r.Dial(addr)
	if err != nil {
		return nil, err
	}
	t.client, t.addr = c, addr
	return c, nil
}

func (t *tracker) seen(usage, oomKills int64, now time.Time) {
	t.lastSeen, t.usage = now, usage
	if oomKills > t.oomKills {
		mOOM.WithLabelValues(t.policy.Namespace, t.policy.Name).Add(float64(oomKills - t.oomKills))
	}
	t.oomKills = oomKills
}

// sample reads full statistics, at most once per half sync period.
func (t *tracker) sample(ctx context.Context) error {
	now := t.r.Now()
	t.mu.Lock()
	fresh := now.Sub(t.statsAt) < t.r.SyncPeriod/2
	t.mu.Unlock()
	if fresh {
		return nil
	}
	c, err := t.connect()
	if err != nil {
		return err
	}
	s, err := c.Stats(ctx)
	if err != nil {
		mAgentErrors.WithLabelValues(t.policy.Namespace, t.policy.Name, "stats").Inc()
		return err
	}
	now = t.r.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stats, t.statsAt = s, now
	t.seen(s.Current, s.OOMKills, now)
	t.history.Add(now, s.Needed())
	return nil
}

// tick runs one reconcile for the pod. mayShrink reserves a shrink slot and is only called
// when one is wanted.
func (t *tracker) tick(ctx context.Context, sampleErr error, mayShrink func() bool) {
	now := t.r.Now()
	t.mu.Lock()
	t.noteRestart(ctx)
	if !t.enforcing() {
		t.mu.Unlock()
		return
	}
	c := findContainer(t.pod, t.spec.ContainerName)
	size := t.size()
	applied, infeasible, problem := resizeState(t.pod, c)
	if applied {
		t.resizeApplied(now)
	}
	cfg := t.config()
	if size < cfg.Bounds.Max && now.Sub(t.lastSeen) >= t.spec.AgentTimeout.Duration && size < t.originalSize() {
		// The pod can no longer say when it needs more, so give it everything.
		t.grow(ctx, size, min(cfg.Bounds.Max, t.originalSize()), "AgentLost")
		t.mu.Unlock()
		return
	}
	if t.liftLimit(ctx) {
		t.mu.Unlock()
		return
	}
	tick := machine.Tick{Request: size, Applied: applied, Infeasible: infeasible, Problem: problem}
	if sampleErr == nil && t.history.Full(now) {
		tick.Proposal = t.proposal()
		tick.CanShrink = policy.WorthShrinking(size, tick.Proposal, cfg.Bounds) && (t.state.Shrinking() || mayShrink())
	}
	action := t.next(tick, now)
	since := t.state.Since
	t.mu.Unlock()
	t.perform(ctx, action, since)
}

// liftLimit raises a limit that an earlier Follow policy lowered, once the policy is Fixed.
// It reports whether it sent a patch. Callers hold mu.
func (t *tracker) liftLimit(ctx context.Context) bool {
	request, limit := t.memory()
	want := min(t.spec.MaxMemory.Value(), t.origLim)
	if t.spec.LimitPolicy != reclaimv1.LimitFixed || t.state.Shrinking() || limit == 0 || limit >= want {
		return false
	}
	pod, err := patchMemory(ctx, t.r.Client, t.pod, t.spec.ContainerName, request, limitFor(&t.spec, request), false)
	if err != nil {
		log.FromContext(ctx).Info("raising the limit failed", "pod", t.pod.Name, "error", err.Error())
		return false
	}
	t.patched(pod)
	return true
}

func (t *tracker) proposal() int64 {
	return policy.Target(t.history.Peak(), t.history.GrowthRate(), t.reaction, t.config().Bounds)
}

// next advances the machine and reports the change. Callers hold mu.
func (t *tracker) next(e machine.Event, now time.Time) machine.Action {
	before := t.state
	var action machine.Action
	t.state, action = machine.Next(t.state, e, t.config(), now)
	if t.state.Phase == before.Phase && t.state.Reason == before.Reason {
		return action
	}
	t.r.wake(t.policy)
	labels := []string{t.policy.Namespace, t.policy.Name}
	mib := func(v int64) int64 { return v >> 20 }
	_, again := e.(machine.Grow) // A larger growth during a pending one is no failure.
	switch {
	case t.state.Phase == machine.Backoff:
		mResizes.WithLabelValues(append(labels, "shrink", t.state.Reason)...).Inc()
		t.event(corev1.EventTypeWarning, "ShrinkFailed", "Shrink", "shrink to %d MiB failed: %s; next attempt after %s",
			mib(t.state.Target), t.state.Reason, t.state.NotBefore.Sub(now).Round(time.Second))
	case t.state.Reason == "Shrunk":
		mResizes.WithLabelValues(append(labels, "shrink", "applied")...).Inc()
		t.event(corev1.EventTypeNormal, "Shrunk", "Shrink", "memory request lowered from %d to %d MiB", mib(before.Previous), mib(before.Target))
	case t.state.Reason == "Grown":
		mResizes.WithLabelValues(append(labels, "grow", "applied")...).Inc()
		t.event(corev1.EventTypeNormal, "Grown", "Grow", "memory request raised from %d to %d MiB", mib(before.Previous), mib(before.Target))
	case !again && before.Growing && t.state.Growing && t.state.Phase == machine.Resizing && t.state.Reason != "GrowthPending":
		mResizes.WithLabelValues(append(labels, "grow", t.state.Reason)...).Inc()
		t.event(corev1.EventTypeWarning, "GrowthBlocked", "Grow", "cannot raise the memory request to %d MiB yet: %s", mib(t.state.Target), t.state.Reason)
	}
	return action
}

func (t *tracker) event(kind, reason, action, format string, args ...any) {
	t.r.Recorder.Eventf(t.pod, nil, kind, reason, action, format, args...)
}

// perform carries out an action and feeds the result back until the machine rests. If a growth
// happens meanwhile, state.Since changes and the rest of the shrink is dropped.
func (t *tracker) perform(ctx context.Context, action machine.Action, since time.Time) {
	for action != machine.None {
		var result machine.Event
		switch action {
		case machine.Purge:
			result = t.purge(ctx, since)
		case machine.Verify:
			result = t.verify(ctx)
		case machine.Resize, machine.Undo:
			result = t.applyShrink(ctx, action, since)
		}
		if result == nil {
			return
		}
		t.mu.Lock()
		if t.state.Growing || !t.state.Since.Equal(since) {
			t.mu.Unlock()
			return
		}
		action = t.next(result, t.r.Now())
		since = t.state.Since
		t.mu.Unlock()
	}
}

func (t *tracker) purge(ctx context.Context, since time.Time) machine.Event {
	c, err := t.connect()
	if err != nil {
		return machine.Failed{Reason: "AgentUnreachable"}
	}
	// The ID is the same if this attempt is retried and different for the next one.
	res, err := c.Purge(ctx, fmt.Sprintf("%.36s-%d", t.pod.UID, since.UnixMilli()))
	if err != nil {
		log.FromContext(ctx).Info("purge failed", "pod", t.pod.Name, "error", err.Error())
		mAgentErrors.WithLabelValues(t.policy.Namespace, t.policy.Name, "purge").Inc()
		return machine.Failed{Reason: "PurgeFailed"}
	}
	mFreed.WithLabelValues(t.policy.Namespace, t.policy.Name).Add(float64(res.Freed()))
	mPurgeSeconds.WithLabelValues(t.policy.Namespace, t.policy.Name).Observe(res.Duration.Seconds())
	return machine.PurgeDone{}
}

func (t *tracker) verify(ctx context.Context) machine.Event {
	c, err := t.connect()
	if err != nil {
		return machine.Failed{Reason: "AgentUnreachable"}
	}
	s, err := c.Stats(ctx)
	if err != nil {
		mAgentErrors.WithLabelValues(t.policy.Namespace, t.policy.Name, "stats").Inc()
		return machine.Failed{Reason: "AgentUnreachable"}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stats, t.statsAt = s, t.r.Now()
	t.seen(s.Current, s.OOMKills, t.statsAt)
	return machine.Verified{Current: s.Current}
}

// applyShrink patches the pod for a shrink or its undo.
func (t *tracker) applyShrink(ctx context.Context, action machine.Action, since time.Time) machine.Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state.Growing || !t.state.Since.Equal(since) {
		return nil
	}
	target := t.state.Target
	if action == machine.Undo {
		target = t.state.Previous
	}
	// A shrink must not overwrite a change it has not seen, so it is conditional.
	// Undoing one is not: leaving the pod too small is worse.
	pod, err := patchMemory(ctx, t.r.Client, t.pod, t.spec.ContainerName, target, limitFor(&t.spec, target), action == machine.Resize)
	if err != nil {
		log.FromContext(ctx).Info("resize patch failed", "pod", t.pod.Name, "error", err.Error())
		if action == machine.Undo {
			return nil // The next tick sees a request nobody asked for and waits; growth still works.
		}
		return machine.Failed{Reason: "PatchRejected"}
	}
	t.patched(pod)
	return nil
}

// patched records a successful patch. Callers hold mu.
func (t *tracker) patched(pod *corev1.Pod) {
	t.pod, t.resizeAt = pod, t.r.Now()
	if t.rewatch != nil {
		t.rewatch() // The watermark depends on the request.
	}
}

func (t *tracker) resizeApplied(now time.Time) {
	if t.resizeAt.IsZero() {
		return
	}
	took := now.Sub(t.resizeAt)
	t.resizeAt = time.Time{}
	direction := "shrink"
	if t.state.Growing {
		direction = "grow"
		// Smooth, but never below what was just measured by more than half.
		t.reaction = max(took, (t.reaction+took)/2)
	}
	mResizeSeconds.WithLabelValues(t.policy.Namespace, t.policy.Name, direction).Observe(took.Seconds())
}

// grow raises the request now. Callers hold mu.
func (t *tracker) grow(ctx context.Context, request, target int64, reason string) bool {
	if target <= request {
		return true
	}
	before := t.state
	t.next(machine.Grow{Request: request, Target: target, Reason: reason}, t.r.Now())
	pod, err := patchMemory(ctx, t.r.Client, t.pod, t.spec.ContainerName, target, limitFor(&t.spec, target), false)
	if err != nil {
		log.FromContext(ctx).Info("growth patch failed", "pod", t.pod.Name, "error", err.Error())
		mResizes.WithLabelValues(t.policy.Namespace, t.policy.Name, "grow", "PatchRejected").Inc()
		t.event(corev1.EventTypeWarning, "GrowthBlocked", "Grow", "cannot raise the memory request: %v", err)
		t.state = before
		return false
	}
	t.patched(pod)
	return true
}

// outOfMemory reports whether a container was, or may have been, OOM killed. containerd learns of
// a kill from an event that does not always arrive. Kubernetes then reports only that the
// container died of SIGKILL, and giving memory back needlessly is the smaller mistake.
func outOfMemory(term *corev1.ContainerStateTerminated) bool {
	return term != nil && (term.Reason == "OOMKilled" || term.ExitCode == 137)
}

// noteRestart gives memory back to a container that was OOM killed, which would otherwise
// restart into the same small limit. Callers hold mu.
func (t *tracker) noteRestart(ctx context.Context) {
	st := findStatus(t.pod, t.spec.ContainerName)
	if st == nil || st.RestartCount <= t.restarts {
		return
	}
	mRestarts.WithLabelValues(t.policy.Namespace, t.policy.Name).Add(float64(st.RestartCount - t.restarts))
	t.restarts = st.RestartCount
	t.oomKills = 0 // The counter belongs to the old cgroup.
	if !outOfMemory(st.LastTerminationState.Terminated) {
		return
	}
	mOOM.WithLabelValues(t.policy.Namespace, t.policy.Name).Inc()
	if size := t.size(); t.enforcing() && size < t.originalSize() {
		t.grow(ctx, size, min(t.spec.MaxMemory.Value(), t.originalSize()), "OOMKilled")
	}
}

// watch follows the agent's usage stream for the pod's lifetime and grows on demand.
func (t *tracker) watch(ctx context.Context) {
	for ctx.Err() == nil {
		if err := t.watchOnce(ctx); err != nil && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(watchRetry):
			}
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
	if bounds := t.config().Bounds; t.enforcing() && size < bounds.Max {
		watermark = bounds.Watermark(size)
	}
	t.mu.Unlock()

	var failed error
	err = c.Watch(watchCtx, watermark, func(e agent.Event) {
		start := t.r.Now()
		t.mu.Lock()
		defer t.mu.Unlock()
		previous, previousAt := t.usage, t.lastSeen
		t.seen(e.Current, e.OOMKills, start)
		if e.Heap != nil { // Once a second: often enough to catch short bursts.
			t.history.Add(start, e.Heap.Needed())
		}
		if !e.Above || !t.enforcing() || watchCtx.Err() != nil {
			return
		}
		// Usage counts pages a purge could free, but asking would take time the pod may not have.
		t.history.Add(start, e.Current)
		rate := 0.0
		if dt := start.Sub(previousAt).Seconds(); dt > 0 && e.Current > previous {
			rate = float64(e.Current-previous) / dt
		}
		current := t.size()
		if !t.grow(ctx, current, policy.Grow(current, e.Current, rate, t.config().Bounds), "Pressure") {
			failed = errors.New("growth patch failed")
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

// report publishes metrics and returns the state to save.
func (t *tracker) report(now time.Time) reclaimv1.PodState {
	t.mu.Lock()
	defer t.mu.Unlock()
	request, limit := t.memory()
	l := []string{t.policy.Namespace, t.policy.Name, t.pod.Name}
	mUsage.WithLabelValues(l...).Set(float64(t.usage))
	mNeeded.WithLabelValues(l...).Set(float64(t.stats.Needed()))
	mReclaimable.WithLabelValues(l...).Set(float64(t.stats.Reclaimable))
	mAllocated.WithLabelValues(l...).Set(float64(t.stats.Allocated))
	mRequest.WithLabelValues(l...).Set(float64(request))
	mLimit.WithLabelValues(l...).Set(float64(limit))
	mOriginal.WithLabelValues(l...).Set(float64(t.origReq))
	up := 0.0
	if now.Sub(t.lastSeen) < t.r.SyncPeriod*2 && !t.statsAt.IsZero() {
		up = 1
	}
	mAgentUp.WithLabelValues(l...).Set(up)
	if !t.savedAt.IsZero() && request < t.origReq {
		mSaved.WithLabelValues(l[:2]...).Add(float64(t.origReq-request) * now.Sub(t.savedAt).Seconds())
	}
	t.savedAt = now

	s := t.state
	out := reclaimv1.PodState{
		Name: t.pod.Name, UID: string(t.pod.UID), Phase: string(s.Phase), Reason: s.Reason,
		Since: timePtr(s.Since), NotBefore: timePtr(s.NotBefore), ShrunkAt: timePtr(s.ShrunkAt),
		Request: bytesQuantity(request), Growing: s.Growing, Failures: int32(s.Failures), Regrowths: int32(s.Regrowths),
		Reclaimable: bytesQuantity(t.stats.Reclaimable), OriginalRequest: bytesQuantity(t.origReq), OriginalLimit: bytesQuantity(t.origLim),
	}
	switch {
	case s.Phase == machine.Resizing || s.Phase == machine.Backoff:
		out.Target, out.Previous = bytesQuantity(s.Target), bytesQuantity(s.Previous)
	case t.history.Full(now) && !t.statsAt.IsZero():
		out.Target = bytesQuantity(t.proposal())
	}
	if out.Target != nil {
		mTarget.WithLabelValues(l...).Set(float64(out.Target.Value()))
	}
	if !t.enforcing() {
		out.Phase, out.Reason = observing, "ObserveMode"
	}
	if up == 0 {
		out.Message = "the agent does not answer; is the sidecar running and libreclaim.so preloaded?"
	}
	mPhase.DeletePartialMatch(map[string]string{"namespace": l[0], "policy": l[1], "pod": l[2]})
	mPhase.WithLabelValues(append(l, out.Phase)...).Set(1)
	return out
}

// stop ends the watch and closes the connection.
func (t *tracker) stop() {
	if t.cancel != nil {
		t.cancel()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client != nil {
		_ = t.client.Close()
		t.client = nil
	}
	forgetPod(t.policy.Namespace, t.policy.Name, t.pod.Name)
}

func timePtr(v time.Time) *metav1.Time {
	if v.IsZero() {
		return nil
	}
	m := metav1.NewTime(v)
	return &m
}

func timeOf(v *metav1.Time) time.Time {
	if v == nil {
		return time.Time{}
	}
	return v.Time
}
