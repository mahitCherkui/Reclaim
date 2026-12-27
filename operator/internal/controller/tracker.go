package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
	"github.com/mahitCherkui/reclaim/operator/internal/agent"
	"github.com/mahitCherkui/reclaim/operator/internal/diagnose"
	"github.com/mahitCherkui/reclaim/operator/internal/guard"
	"github.com/mahitCherkui/reclaim/operator/internal/machine"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

var (
	errRejected = errors.New("the API server refused a growth")
	errMoved    = errors.New("somebody else resized the pod")
)

const (
	backoffBase   = 10 * time.Second
	backoffMax    = 10 * time.Minute
	watchRetry    = 500 * time.Millisecond
	watchRetryMax = 30 * time.Second
	// A growth refused this long ago and not tried again since is not needed any more.
	rejectedFor = 2 * watchRetryMax
	// An agent that did not answer is asked again after this long. Waiting for it holds up other pods.
	silentRetry = 10 * time.Second
	// How often the agent compares usage with the watermark. With Follow a late growth can get the
	// container killed. With Fixed it only delays a reservation, and waking up costs CPU.
	followInterval = 50 * time.Millisecond
	fixedInterval  = 250 * time.Millisecond
	heartbeat      = time.Second // how often the agent reports by itself
	// The diagnosis compares the lows of periods. They start this long and double as the pod ages.
	diagnosePeriod = 10 * time.Second
	diagnoseEvery  = 30 * time.Second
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
	advisor  *policy.Advisor
	stats    agent.Stats
	statsAt  time.Time
	pushedAt time.Time // when the agent last sent stats by itself
	lastSeen time.Time // last word from the agent
	usage    int64     // most recent, from a watch or a full reading
	used     int64     // the part of it that counts, see use
	swap     int64
	oomKills int64
	origReq  int64
	origLim  int64
	// limitManaged says that Follow may have changed the limit. Until recorded is set, the original size is
	// not known to be saved, and nothing may be changed.
	limitManaged, recorded bool

	reaction time.Duration
	resizeAt time.Time // when the pending resize was patched; zero if none
	savedAt  time.Time
	restarts int32 // of the container, as last seen
	settled  int32 // of those, the ones after which nothing is left to do
	client   agent.Client
	addr     string
	silentAt time.Time // when the agent last failed to answer
	silent   error
	// unapplied is since when the node has not applied a size that nobody here is waiting for.
	unapplied time.Time

	recorder  *diagnose.Recorder
	finding   diagnose.Finding
	foundAt   time.Time
	leakSaid  bool
	checked   int // predictions already counted, and how many of them were right
	right     int
	why       string // evidence for the resize under way
	decision  string
	decidedAt time.Time
	guarded   guard.State
	guardWhy  string

	waits    string // what keeps a shrink from starting
	rejected string // why the API server refused the last growth; empty once one succeeded or none is needed
	// When that was, and how long recoveries wait before they try again.
	rejectedAt time.Time
	retryAfter time.Duration
	stopped    bool
	cancel     context.CancelFunc
	rewatch    context.CancelFunc // restarts the watch with a new watermark
}

func (t *tracker) config() machine.Config {
	return machine.Config{
		Bounds: policy.Bounds{
			Min: t.spec.MinMemory.Value(), Max: highest(&t.spec, t.ownLimit()),
			HeadroomPercent: int64(t.spec.HeadroomPercent), MinShrinkPercent: int64(t.spec.MinShrinkPercent),
			GrowAtPercent: int64(t.spec.GrowAtPercent),
		},
		Cooldown: t.spec.Cooldown.Duration, ResizeTimeout: t.spec.ResizeTimeout.Duration,
		BackoffBase: backoffBase, BackoffMax: backoffMax,
	}
}

// configure passes the policy's choices to the advisor. Callers hold mu.
func (t *tracker) configure() {
	learned, fixed := t.spec.Strategy == reclaimv1.StrategyLearned, t.fixed()
	t.advisor.SetWindow(t.spec.Window.Duration)
	// With Follow, a smaller size is a smaller limit, and tighter means more OOM kills. Only the part
	// that adds memory is safe there.
	t.advisor.Adaptive, t.advisor.PreGrow = learned && fixed, learned
	t.advisor.BreakEven = t.spec.Cooldown.Duration
	if t.spec.BreakEven != nil {
		t.advisor.BreakEven = t.spec.BreakEven.Duration
	}
}

func (t *tracker) fixed() bool { return t.spec.LimitPolicy == reclaimv1.LimitFixed }

func (t *tracker) enforcing() bool { return t.spec.Mode == reclaimv1.ModeEnforce }

// mayResize reports whether this pod's size may be changed at all. Callers hold mu.
func (t *tracker) mayResize() bool { return t.enforcing() && t.recorded }

// arm allows resizes, once the original size is known to be saved.
func (t *tracker) arm() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.enforcing() && !t.recorded {
		t.recorded = true
		t.restartWatch()
	}
}

func (t *tracker) restartWatch() {
	if t.rewatch != nil {
		t.rewatch() // The watermark depends on the size and the policy.
	}
}

// ownLimit is the limit that the pod's owner chose: the present one, unless Follow changed it.
func (t *tracker) ownLimit() int64 {
	if t.limitManaged {
		return t.origLim
	}
	_, limit := t.memory()
	return limit
}

// limitPatch is the limit to send along with a request. 0 leaves it alone.
func (t *tracker) limitPatch(request int64) int64 {
	switch {
	case !t.fixed():
		return request
	case t.limitManaged:
		return t.origLim
	}
	return 0
}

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
	if pod.Generation < t.pod.Generation {
		return
	}
	before := t.size()
	t.pod = pod
	if t.size() != before {
		t.restartWatch()
	}
}

// connect returns a client for the pod's current address.
func (t *tracker) connect() (agent.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return nil, errors.New("the pod is no longer managed")
	}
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

// use is the part of a container's usage that its size has to cover. With Follow that is all of it,
// because the limit counts page cache too, and dropping it takes time a burst may not leave. With Fixed
// the request only reserves memory, and nobody needs a reservation for what the kernel drops first. Page
// cache in active use counts: the kubelet counts it too when it picks pods to evict.
func (t *tracker) use(current, inactiveFile int64) int64 {
	if t.fixed() {
		return max(0, current-inactiveFile)
	}
	return current
}

func (t *tracker) seen(current, inactiveFile, swap, oomKills int64, now time.Time) {
	t.lastSeen, t.usage, t.used, t.swap = now, current, t.use(current, inactiveFile), swap
	if oomKills > t.oomKills {
		mOOM.WithLabelValues(t.policy.Namespace, t.policy.Name).Add(float64(oomKills - t.oomKills))
	}
	t.oomKills = oomKills
}

// sample reads full statistics, at most once per half sync period, and not at all while the agent
// sends them by itself: every reading costs the service CPU.
func (t *tracker) sample(ctx context.Context) error {
	now := t.r.Now()
	t.mu.Lock()
	fresh := now.Sub(t.statsAt) < t.r.SyncPeriod/2 || now.Sub(t.pushedAt) < 2*heartbeat
	silent := t.silent
	if now.Sub(t.silentAt) >= silentRetry {
		silent = nil
	}
	t.mu.Unlock()
	if fresh {
		return nil
	}
	if silent != nil {
		return silent
	}
	c, err := t.connect()
	if err != nil {
		return err
	}
	s, err := c.Stats(ctx)
	if err != nil {
		if status.Code(err) == codes.DeadlineExceeded { // Others fail at once and cost nothing.
			t.mu.Lock()
			t.silentAt, t.silent = t.r.Now(), err
			t.mu.Unlock()
		}
		mAgentErrors.WithLabelValues(t.policy.Namespace, t.policy.Name, "stats").Inc()
		return err
	}
	now = t.r.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stats, t.statsAt = s, now
	t.record(now, s.Usage)
	t.seen(s.Current, s.InactiveFile, s.Swap, s.OOMKills, now)
	t.advisor.Add(now, s.Needed())
	return nil
}

// record passes a reading to the diagnosis. Callers hold mu.
func (t *tracker) record(now time.Time, u policy.Usage) {
	if u.Active > 0 { // An older sidecar does not send it, and without it everything looks like the application.
		t.recorder.Add(now, diagnose.Sample{Current: u.Current, Allocated: u.Allocated, Active: u.Active, Reclaimable: u.Reclaimable,
			File: u.InactiveFile + u.ActiveFile, Shared: u.Shared, Kernel: u.Kernel})
	}
}

// tick runs one reconcile for the pod. mayShrink reserves a shrink slot and is only called
// when one is wanted.
func (t *tracker) tick(ctx context.Context, sampleErr error, mayShrink func() bool) {
	now := t.r.Now()
	t.mu.Lock()
	t.noteRestart(ctx)
	t.noteUse(now)
	// Also corrects what was claimed for a shrink that was not started or did not work out.
	defer func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.r.savings.set(t.pod.UID, t.saving())
	}()
	if !t.mayResize() {
		t.mu.Unlock()
		return
	}
	t.waits = ""
	if t.rejected != "" && now.Sub(t.rejectedAt) >= rejectedFor {
		t.rejected, t.retryAfter = "", 0
	}
	c := findContainer(t.pod, t.spec.ContainerName)
	size := t.size()
	if t.guarded == guard.Open && !t.state.Growing && size < t.originalSize() {
		t.recover(ctx, size, "ObjectiveMissed", t.guardWhy)
		t.mu.Unlock()
		return
	}
	applied, infeasible, problem := resizeState(t.pod, c)
	if applied {
		t.resizeApplied(now)
	}
	cfg := t.config()
	if size < cfg.Bounds.Max && now.Sub(t.lastSeen) >= t.spec.AgentTimeout.Duration && size < t.originalSize() {
		// The pod can no longer say when it needs more, so give it everything.
		t.recover(ctx, size, "AgentLost", "the agent has not answered for "+now.Sub(t.lastSeen).Round(time.Second).String())
		t.mu.Unlock()
		return
	}
	if t.neverApplied(applied, now) && size < t.originalSize() {
		t.recover(ctx, size, "NotApplied", "the node did not apply a smaller size, and nobody was waiting for it any more")
		t.mu.Unlock()
		return
	}
	if t.liftLimit(ctx) {
		t.mu.Unlock()
		return
	}
	tick := machine.Tick{Request: size, Applied: applied, Infeasible: infeasible, Problem: problem}
	if sampleErr == nil && t.advisor.Full(now) {
		tick.Proposal = t.proposal()
		worthwhile := policy.WorthShrinking(size, tick.Proposal, cfg.Bounds)
		if !worthwhile && policy.WorthShrinking(size, policy.Target(t.stats.Needed()-t.stats.ActiveFile, 0, 0, cfg.Bounds), cfg.Bounds) {
			// The kubelet counts it too when it picks pods to evict, so the request covers it.
			t.waits = "PageCacheInUse"
		}
		if worthwhile && !t.state.Shrinking() && t.allowed(now) {
			tick.Proposal = t.withinNode(ctx, tick.Proposal)
			ready := policy.WorthShrinking(size, tick.Proposal, cfg.Bounds)
			if !ready && t.waits == "" {
				t.waits = "NodeSavingsLimit"
			}
			tick.CanShrink = ready && mayShrink()
		}
	}
	action := t.next(tick, now)
	if action == machine.Purge {
		t.why = t.advisor.Explain(now)
	}
	since := t.state.Since
	t.mu.Unlock()
	t.perform(ctx, action, since)
}

// neverApplied reports whether the node has long failed to apply a size that the machine is not waiting for.
// That is left when an undo fails, or when an operator dies between a patch and saving it. Callers hold mu.
func (t *tracker) neverApplied(applied bool, now time.Time) bool {
	if applied || t.state.Phase == machine.Resizing {
		t.unapplied = time.Time{}
		return false
	}
	if t.unapplied.IsZero() {
		t.unapplied = now
	}
	return now.Sub(t.unapplied) >= t.spec.ResizeTimeout.Duration
}

func (t *tracker) paused() bool {
	return t.r.Paused || t.spec.Paused || t.pod.Annotations[pausedAnnotation] == "true"
}

// allowed reports whether a new shrink may start, and otherwise sets waits. Callers hold mu.
func (t *tracker) allowed(now time.Time) bool {
	b := t.config().Bounds
	switch {
	case t.paused():
		t.waits = "Paused"
	case t.guarded != guard.Closed:
		t.waits = objective[t.guarded]
	case t.swap > 0:
		// Part of what the container needs is not in its usage, so any size computed from that is too small.
		t.waits = "Swapping"
	case t.spec.CPUBudgetPercent > 0 && now.Before(t.state.ShrinkAfter):
		t.waits = "CPUBudget"
	case now.Before(t.state.NotBefore) && !t.state.Growing: // A slot taken now would only keep others waiting.
	case !t.roomAfterPurge(b):
		t.waits = "UsageAboveTarget" // Not even a purge that frees everything would leave room.
	default:
		return true
	}
	return false
}

// roomAfterPurge reports whether a purge that frees everything would make a shrink worthwhile. Callers hold mu.
func (t *tracker) roomAfterPurge(b policy.Bounds) bool {
	left := max(0, t.used-t.stats.Reclaimable)
	return policy.WorthShrinking(t.size(), policy.SafeTarget(t.proposal(), left, b), b)
}

// liftLimit raises a limit that an earlier Follow policy lowered back to the original, once the policy
// is Fixed.
// It reports whether it sent a patch. Callers hold mu.
func (t *tracker) liftLimit(ctx context.Context) bool {
	request, limit := t.memory()
	if !t.fixed() || !t.limitManaged || t.state.Shrinking() {
		return false
	}
	if limit < t.origLim {
		if err := t.resize(ctx, request, t.origLim); err != nil {
			log.FromContext(ctx).Info("raising the limit failed", "pod", t.pod.Name, "error", err.Error())
			return false
		}
	}
	t.limitManaged = false // From now on it belongs to the pod's owner again.
	return limit < t.origLim
}

func (t *tracker) proposal() int64 {
	return t.advisor.Target(t.r.Now(), t.reaction, t.fixed(), t.config().Bounds)
}

// growTarget is the size to move to when usage has crossed the watermark. Callers hold mu.
func (t *tracker) growTarget(size, current int64, rate float64) int64 {
	return t.advisor.GrowTarget(size, current, rate, t.fixed(), t.config().Bounds)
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
		t.event(corev1.EventTypeNormal, "Shrunk", "Shrink", "%s", t.decide("memory request lowered from %d to %d MiB: %s", mib(before.Previous), mib(before.Target), t.why))
	case t.state.Reason == "Grown":
		mResizes.WithLabelValues(append(labels, "grow", "applied")...).Inc()
		t.event(corev1.EventTypeNormal, "Grown", "Grow", "%s", t.decide("memory request raised from %d to %d MiB: %s", mib(before.Previous), mib(before.Target), t.why))
	case !again && before.Growing && t.state.Growing && t.state.Phase == machine.Resizing && t.state.Reason != "GrowthPending":
		mResizes.WithLabelValues(append(labels, "grow", t.state.Reason)...).Inc()
		t.event(corev1.EventTypeWarning, "GrowthBlocked", "Grow", "cannot raise the memory request to %d MiB yet: %s", mib(t.state.Target), t.state.Reason)
	}
	return action
}

// decide records a finished resize. Callers hold mu.
func (t *tracker) decide(format string, args ...any) string {
	t.decision, t.decidedAt = strings.TrimSuffix(fmt.Sprintf(format, args...), ": "), t.r.Now()
	return t.decision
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
	id := fmt.Sprintf("%.36s-%d", t.pod.UID, since.UnixMilli())
	res, err := c.Purge(ctx, id)
	if status.Code(err) == codes.Unavailable { // The connection broke. The agent may have purged all the same, and then says how it went.
		res, err = c.Purge(ctx, id)
	}
	if err != nil {
		log.FromContext(ctx).Info("purge failed", "pod", t.pod.Name, "error", err.Error())
		mAgentErrors.WithLabelValues(t.policy.Namespace, t.policy.Name, "purge").Inc()
		return machine.Failed{Reason: "PurgeFailed"}
	}
	mFreed.WithLabelValues(t.policy.Namespace, t.policy.Name).Add(float64(res.Freed()))
	mPurgeSeconds.WithLabelValues(t.policy.Namespace, t.policy.Name).Observe(res.Duration.Seconds())
	mShrinkCPU.WithLabelValues(t.policy.Namespace, t.policy.Name).Add(res.Cost.Seconds())
	t.mu.Lock()
	defer t.mu.Unlock()
	// Set here and not through the machine: the CPU is spent even if a growth cut this shrink short.
	if wait := policy.BudgetWait(res.Cost, res.ServiceCPU, res.Elapsed, int64(t.spec.CPUBudgetPercent)); wait > 0 {
		t.state.ShrinkAfter = t.r.Now().Add(wait)
	}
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
	t.seen(s.Current, s.InactiveFile, s.Swap, s.OOMKills, t.statsAt)
	return machine.Verified{Current: t.used}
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
	if err := t.resize(ctx, target, t.limitPatch(target)); err != nil {
		log.FromContext(ctx).Info("resize patch failed", "pod", t.pod.Name, "error", err.Error())
		switch {
		case action == machine.Undo:
			return nil // neverApplied gives the memory back if the node never applies the smaller size.
		case errors.Is(err, errMoved):
			return machine.Failed{Reason: "ExternalResize"}
		}
		return machine.Failed{Reason: "PatchRejected"}
	}
	return nil
}

// resize patches the pod if it still has the size it is believed to have. Otherwise it looks what size the
// pod has now and returns errMoved. Callers hold mu.
func (t *tracker) resize(ctx context.Context, request, limit int64) error {
	pod, err := patchMemory(ctx, t.r.Client, t.pod, t.spec.ContainerName, request, limit)
	if err == nil {
		t.patched(pod)
		return nil
	}
	if !apierrors.IsInvalid(err) && !apierrors.IsConflict(err) {
		return err
	}
	live := &corev1.Pod{}
	if t.r.Live.Get(ctx, client.ObjectKeyFromObject(t.pod), live) != nil || live.UID != t.pod.UID {
		return err
	}
	c := findContainer(live, t.spec.ContainerName)
	if c == nil {
		return err
	}
	wasRequest, wasLimit := t.memory()
	if request, limit := memoryOf(c.Resources); request == wasRequest && limit == wasLimit {
		return err // The new size itself is not allowed.
	}
	t.pod = live
	t.restartWatch()
	return errMoved
}

// patched records a successful patch. Callers hold mu.
func (t *tracker) patched(pod *corev1.Pod) {
	t.pod, t.resizeAt = pod, t.r.Now()
	t.restartWatch()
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
func (t *tracker) grow(ctx context.Context, request, target int64, reason, why string) bool {
	err := errMoved
	for range 3 { // If the pod has another size than believed, it may be larger already.
		if target <= request {
			return true
		}
		if err = t.resize(ctx, target, t.limitPatch(target)); !errors.Is(err, errMoved) {
			break
		}
		request = t.size()
	}
	if err != nil {
		log.FromContext(ctx).Info("growth patch failed", "pod", t.pod.Name, "error", err.Error())
		mResizes.WithLabelValues(t.policy.Namespace, t.policy.Name, "grow", "PatchRejected").Inc()
		if t.rejected != err.Error() { // Every retry fails the same way.
			t.event(corev1.EventTypeWarning, "GrowthBlocked", "Grow", "cannot raise the memory request: %v", err)
		}
		t.rejected, t.rejectedAt = err.Error(), t.r.Now()
		t.retryAfter = min(max(2*t.retryAfter, watchRetry), watchRetryMax)
		return false
	}
	t.rejected, t.retryAfter, t.why = "", 0, why
	t.next(machine.Grow{Request: request, Target: target, Reason: reason}, t.r.Now())
	return true
}

// recover gives a pod its original size back. After a refusal it waits before it asks again: every tick
// comes here as long as the reason lasts. Callers hold mu.
func (t *tracker) recover(ctx context.Context, size int64, reason, why string) bool {
	if t.rejected != "" && t.r.Now().Sub(t.rejectedAt) < t.retryAfter {
		return false
	}
	return t.grow(ctx, size, min(t.config().Bounds.Max, t.originalSize()), reason, why)
}

// growAhead raises the request if the pod's rhythm says a burst is about to come. Callers hold mu.
func (t *tracker) growAhead(ctx context.Context, now time.Time) {
	size := t.size()
	// Time for the resize itself, for the reading that triggers it, and to be there first.
	lead := 2*t.reaction + 2*heartbeat
	if target := t.advisor.GrowAhead(now, size, lead, t.fixed(), t.config().Bounds); target > size && !t.state.Growing && t.rejected == "" {
		t.grow(ctx, size, target, "Predicted", "earlier quiet periods that reached this age were about to end")
	}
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
	if st == nil || st.RestartCount <= t.settled {
		return
	}
	killed := outOfMemory(st.LastTerminationState.Terminated)
	if st.RestartCount > t.restarts {
		mRestarts.WithLabelValues(t.policy.Namespace, t.policy.Name).Add(float64(st.RestartCount - t.restarts))
		t.restarts = st.RestartCount
		t.oomKills = 0 // The counter belongs to the old cgroup.
		// So does the growth seen so far. The finding stays until there is a new one.
		t.recorder = diagnose.NewRecorder(diagnosePeriod)
		if killed {
			mOOM.WithLabelValues(t.policy.Namespace, t.policy.Name).Inc()
		}
	}
	if size := t.size(); killed && t.mayResize() && size < t.originalSize() &&
		!t.recover(ctx, size, "OOMKilled", "the container was killed for lack of memory") {
		return // The next tick tries again.
	}
	t.settled = st.RestartCount
}

// stop ends the watch and closes the connection.
func (t *tracker) stop() {
	if t.cancel != nil {
		t.cancel()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
	if t.client != nil {
		_ = t.client.Close()
		t.client = nil
	}
	forgetPod(t.policy.Namespace, t.policy.Name, t.pod.Name)
}
