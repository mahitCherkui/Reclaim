// Package controller connects the policy maths and the state machine to Kubernetes.
package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
	"github.com/mahitCherkui/reclaim/operator/internal/agent"
	"github.com/mahitCherkui/reclaim/operator/internal/diagnose"
	"github.com/mahitCherkui/reclaim/operator/internal/guard"
	"github.com/mahitCherkui/reclaim/operator/internal/machine"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

const (
	finalizer = "reclaim.dev/restore-memory"
	// pausedAnnotation on a pod stops new shrinks of that pod.
	pausedAnnotation = "reclaim.dev/paused"
	// podParallelism bounds agent calls per policy, not pods.
	podParallelism = 32
	statusInterval = 10 * time.Second
	restoreTimeout = time.Minute
	restoreRetry   = 5 * time.Second
	observing      = "Observing"
	// restoring is the phase of a pod that could not get its original size back yet.
	restoring = "Restoring"
	// restorePending is its reason until the node has had time to apply it.
	restorePending = "RestorePending"
	// maxPods keeps the policy, whose status describes every pod, well below the 1.5 MiB that etcd accepts.
	maxPods = 1000
)

var (
	errSelector = errors.New("the selector is not valid")
	errOldCRD   = errors.New("the API server dropped a field of the status: the ReclaimPolicy CRD is older than this operator. Apply the CRD of this release")
)

// Reconciler manages every ReclaimPolicy.
type Reconciler struct {
	client.Client
	// Live reads from the API server and not from the cache, which can lag behind the operator's own patches.
	Live       client.Reader
	Recorder   events.EventRecorder
	Dial       agent.Dialer
	Now        func() time.Time
	SyncPeriod time.Duration
	// MaxNodeSavingsPercent limits what is freed on one node to a share of its allocatable memory.
	// 0 sets no limit.
	MaxNodeSavingsPercent int64
	// NodeSavingsCeilingPercent lets that limit follow what the pods of a node were seen to use together
	// over NodeHistory, up to this share. 0 keeps the limit fixed.
	NodeSavingsCeilingPercent int64
	NodeHistory               time.Duration
	// Paused stops new shrinks everywhere.
	Paused bool
	// Query reads the objectives of policies with a guard. Nil if the operator has no Prometheus.
	Query guard.Query
	// Lifetime bounds the watch goroutines, which outlive single reconciles.
	Lifetime context.Context

	initOnce sync.Once
	mu       sync.Mutex // guards the maps below
	trackers map[types.UID]*tracker
	statusAt map[types.NamespacedName]time.Time
	rivalsIn map[string]rivalEntry              // by namespace
	deleting map[types.NamespacedName]time.Time // when restoring began
	wakeups  chan event.GenericEvent
	savings  nodeSavings
	guards   map[types.NamespacedName]*guard.Guard
	oldCRD   atomic.Bool
}

// +kubebuilder:rbac:groups=reclaim.dev,resources=reclaimpolicies,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=reclaim.dev,resources=reclaimpolicies/status,verbs=update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/resize,verbs=patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=list
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=list

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.wakeups = make(chan event.GenericEvent, 1024)
	// The default waits up to 16 minutes, and a pod that was killed for lack of memory should not.
	retries := workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](100*time.Millisecond, 30*time.Second)
	b := ctrl.NewControllerManagedBy(mgr)
	if r.MaxNodeSavingsPercent > 0 {
		// Starts nothing by itself. It makes the controller wait for the nodes, and fail loudly if it may
		// not read them, instead of blocking the first reconcile while it holds a pod's lock.
		b = b.Watches(&corev1.Node{}, handler.Funcs{})
	}
	return b.
		For(&reclaimv1.ReclaimPolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.policiesFor)).
		WatchesRawSource(source.Channel(r.wakeups, &handler.EnqueueRequestForObject{})).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: 8, RateLimiter: retries}).
		Complete(r)
}

// wake asks for a prompt reconcile. Dropping one is harmless: the next sync covers it.
func (r *Reconciler) wake(key types.NamespacedName) {
	p := &reclaimv1.ReclaimPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	select {
	case r.wakeups <- event.GenericEvent{Object: p}:
	default:
	}
}

func (r *Reconciler) policiesFor(ctx context.Context, obj client.Object) []reconcile.Request {
	var list reclaimv1.ReclaimPolicyList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		if matches(&list.Items[i], obj) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return out
}

func matches(p *reclaimv1.ReclaimPolicy, pod client.Object) bool {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.Selector)
	return err == nil && !sel.Empty() && sel.Matches(labels.Set(pod.GetLabels()))
}

// Reconcile brings one policy's pods up to date.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.initOnce.Do(func() {
		r.trackers = map[types.UID]*tracker{}
		r.statusAt = map[types.NamespacedName]time.Time{}
		r.rivalsIn = map[string]rivalEntry{}
		r.deleting = map[types.NamespacedName]time.Time{}
		r.guards = map[types.NamespacedName]*guard.Guard{}
	})
	var p reclaimv1.ReclaimPolicy
	if err := r.Get(ctx, req.NamespacedName, &p); err != nil {
		if apierrors.IsNotFound(err) {
			r.keepOnly(req.NamespacedName, nil)
			r.forget(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !p.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &p)
	}
	if p.Spec.Mode == reclaimv1.ModeEnforce && controllerutil.AddFinalizer(&p, finalizer) {
		if err := r.Update(ctx, &p); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}

	pods, total, err := r.runningPods(ctx, &p)
	if err != nil && !errors.Is(err, errSelector) { // With a broken selector there are no pods, and all get their size back.
		return ctrl.Result{}, err
	}
	selectorErr := err
	blockers, sure, err := r.findBlockers(ctx, &p)
	if err != nil {
		return ctrl.Result{}, err
	}

	saved := map[string]reclaimv1.PodState{}
	for _, s := range p.Status.Pods {
		saved[s.UID] = s
	}
	states := make([]reclaimv1.PodState, len(pods))
	managed := make([]*tracker, len(pods))
	keep := map[types.UID]bool{}
	fresh := false // some pod's original size is not saved yet
	for i, pod := range pods {
		old := saved[string(pod.UID)]
		reason, message := blockers(pod)
		if reason == "" {
			reason, message = unsupported(pod, &p.Spec, &old)
		}
		if reason != "" {
			states[i] = r.refuse(&p, pod, old, reason, message)
			continue
		}
		keep[pod.UID] = true
		// What was saved while observing is not a promise to restore it. Nor does it say that the limit changes.
		fresh = fresh || old.OriginalRequest == nil || p.Spec.Mode == reclaimv1.ModeEnforce &&
			(old.Phase == observing || p.Spec.LimitPolicy == reclaimv1.LimitFollow && !old.LimitManaged)
		managed[i] = r.track(&p, pod, old)
	}
	r.keepOnly(req.NamespacedName, keep)
	// In Observe mode every pod gets its original size back. In Enforce mode only those that this
	// policy no longer manages do, because nothing would grow them any more.
	failed := r.restore(ctx, &p, func(uid string) bool {
		return p.Spec.Mode == reclaimv1.ModeEnforce && keep[types.UID(uid)]
	})
	for i := range states {
		if managed[i] == nil && failed[states[i].UID] == nil { // Restored once. From now on its size is somebody else's choice.
			states[i].OriginalRequest, states[i].OriginalLimit, states[i].LimitManaged = nil, nil, false
		}
	}

	// Shrinks already under way hold a slot, wherever they are in the machine.
	var shrinking atomic.Int32
	for _, t := range managed {
		if t != nil && t.shrinking() {
			shrinking.Add(1)
		}
	}
	mayShrink := func() bool {
		if sure && shrinking.Add(1) <= p.Spec.MaxConcurrentShrinks {
			return true
		}
		if sure {
			shrinking.Add(-1)
		}
		return false
	}
	guarded, guardWhy := r.checkGuard(ctx, &p)
	setGuardMetric(req.NamespacedName, guarded, p.Spec.Guard != nil)
	var g errgroup.Group
	g.SetLimit(podParallelism)
	for i, t := range managed {
		if t == nil {
			continue
		}
		g.Go(func() error {
			err := t.sample(ctx)
			// Original sizes must be saved before the first change, so that a crash
			// cannot lose what to restore.
			if !fresh {
				t.arm()
				t.start(r.Lifetime)
				t.setGuard(guarded, guardWhy)
				t.tick(ctx, err, mayShrink)
			}
			states[i] = t.report(r.Now())
			if failed[states[i].UID] != nil && states[i].Phase == observing {
				states[i].Phase, states[i].Reason = restoring, restoreReason(failed[states[i].UID])
			}
			return nil
		})
	}
	_ = g.Wait()

	// Pods that the selector no longer covers are remembered until they have their size back.
	present := map[string]bool{}
	for _, s := range states {
		present[s.UID] = true
	}
	for _, s := range p.Status.Pods {
		if failed[s.UID] != nil && !present[s.UID] {
			states = append(states, reclaimv1.PodState{Name: s.Name, UID: s.UID, Phase: restoring, Reason: restoreReason(failed[s.UID]),
				OriginalRequest: s.OriginalRequest, OriginalLimit: s.OriginalLimit, LimitManaged: s.LimitManaged})
		}
	}
	if err := r.saveStatus(ctx, &p, states, total, failed, guarded, selectorErr); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fresh {
		return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
	}
	return ctrl.Result{RequeueAfter: r.SyncPeriod}, nil
}

// checkGuard evaluates the policy's objective. One policy is never reconciled twice at a time, so only
// the map needs the lock.
func (r *Reconciler) checkGuard(ctx context.Context, p *reclaimv1.ReclaimPolicy) (guard.State, string) {
	if p.Spec.Guard == nil || p.Spec.Mode != reclaimv1.ModeEnforce {
		return guard.Closed, ""
	}
	if r.Query == nil {
		return guard.Blind, "the operator was started without --prometheus-url"
	}
	key := client.ObjectKeyFromObject(p)
	r.mu.Lock()
	g := r.guards[key]
	if g == nil {
		g = &guard.Guard{Query: r.Query}
		if s := p.Status.Guard; s != nil {
			g.Resume(timeOf(s.Until), time.Duration(s.HoldSeconds)*time.Second)
		}
		r.guards[key] = g
	}
	r.mu.Unlock()
	g.Expression, g.Max = p.Spec.Guard.Query, p.Spec.Guard.Max.AsApproximateFloat64()
	state, why := g.Check(r.Now())
	if state == guard.Blind {
		log.FromContext(ctx).Info("cannot read the objective", "error", g.Err().Error())
	}
	return state, why
}

// guardStatus is what a later operator needs to know about the objective.
func (r *Reconciler) guardStatus(p *reclaimv1.ReclaimPolicy, state guard.State) *reclaimv1.GuardStatus {
	if p.Spec.Guard == nil {
		return nil
	}
	out := &reclaimv1.GuardStatus{State: string(state)}
	r.mu.Lock()
	defer r.mu.Unlock()
	if g := r.guards[client.ObjectKeyFromObject(p)]; g != nil {
		until, hold := g.Hold()
		out.Until, out.HoldSeconds = timePtr(until), int64(hold/time.Second)
	}
	return out
}

func setGuardMetric(key types.NamespacedName, state guard.State, used bool) {
	mGuard.DeletePartialMatch(map[string]string{"namespace": key.Namespace, "policy": key.Name})
	for _, s := range guard.States {
		if used {
			v := 0.0
			if s == state {
				v = 1
			}
			mGuard.WithLabelValues(key.Namespace, key.Name, string(s)).Set(v)
		}
	}
}

// forget drops what is known about a policy that is gone.
func (r *Reconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.guards, key)
	delete(r.deleting, key)
	delete(r.statusAt, key)
	setGuardMetric(key, guard.Closed, false)
}

// objective names the states of the guard for people.
var objective = map[guard.State]string{guard.Open: "ObjectiveMissed", guard.Blind: "ObjectiveUnknown"}

func (t *tracker) setGuard(s guard.State, why string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s != t.guarded && s != guard.Closed {
		t.event(corev1.EventTypeWarning, objective[s], "Guard", "%s", why)
	}
	t.guarded, t.guardWhy = s, why
}

// runningPods returns the pods to manage, at most maxPods, and how many match.
func (r *Reconciler) runningPods(ctx context.Context, p *reclaimv1.ReclaimPolicy) ([]*corev1.Pod, int, error) {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.Selector)
	if err != nil || sel.Empty() {
		return nil, 0, fmt.Errorf("%w: %w", errSelector, cmp.Or(err, errors.New("it is empty")))
	}
	var list corev1.PodList
	if err := r.List(ctx, &list, client.InNamespace(p.Namespace), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, 0, err
	}
	var out []*corev1.Pod
	for i := range list.Items {
		pod := &list.Items[i]
		if pod.DeletionTimestamp.IsZero() && pod.Status.Phase == corev1.PodRunning {
			out = append(out, pod)
		}
		if pod.Status.Reason == "Evicted" && r.tracked(pod.UID) { // It is forgotten next, so this counts once.
			resource := "other" // The kubelet names it only in this message.
			if strings.Contains(pod.Status.Message, "low on resource: memory") {
				resource = "memory"
			}
			mEvictions.WithLabelValues(p.Namespace, p.Name, resource).Inc()
			r.Recorder.Eventf(pod, p, corev1.EventTypeWarning, "ManagedPodEvicted", "Manage", "%s", pod.Status.Message)
		}
	}
	slices.SortFunc(out, func(a, b *corev1.Pod) int { return cmp.Compare(a.Name, b.Name) })
	total := len(out)
	if total > maxPods { // Those already managed go first, so that none is dropped with a changed size.
		known := map[string]bool{}
		for _, s := range p.Status.Pods {
			known[s.UID] = true
		}
		slices.SortStableFunc(out, func(a, b *corev1.Pod) int {
			return cmp.Compare(rank(known[string(a.UID)]), rank(known[string(b.UID)]))
		})
		out = out[:maxPods]
	}
	return out, total, nil
}

func rank(first bool) int {
	if first {
		return 0
	}
	return 1
}

func (r *Reconciler) tracked(uid types.UID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.trackers[uid] != nil
}

func (r *Reconciler) refuse(p *reclaimv1.ReclaimPolicy, pod *corev1.Pod, old reclaimv1.PodState, reason, message string) reclaimv1.PodState {
	if old.Phase != "Refused" || old.Reason != reason {
		mRefusals.WithLabelValues(p.Namespace, p.Name, reason).Inc()
		r.Recorder.Eventf(pod, p, corev1.EventTypeWarning, "ReclaimRefused", "Manage", "%s", message)
	}
	return reclaimv1.PodState{Name: pod.Name, UID: string(pod.UID), Phase: "Refused", Reason: reason, Message: message,
		OriginalRequest: old.OriginalRequest, OriginalLimit: old.OriginalLimit, LimitManaged: old.LimitManaged}
}

// track returns the pod's tracker, creating it from saved state after a restart.
func (r *Reconciler) track(p *reclaimv1.ReclaimPolicy, pod *corev1.Pod, saved reclaimv1.PodState) *tracker {
	key := client.ObjectKeyFromObject(p)
	r.mu.Lock()
	t := r.trackers[pod.UID]
	r.mu.Unlock()
	if t != nil && t.policy != key { // It would go on watching and growing the pod for the other policy.
		t.stop()
		t = nil
	}
	if t != nil { // A patch may be under way, so nothing else may wait for this lock.
		t.mu.Lock()
		defer t.mu.Unlock()
		if !apiequality.Semantic.DeepEqual(t.spec, p.Spec) {
			t.spec = p.Spec
			t.configure()
			t.recorded = false // What is saved may not cover what the new policy changes.
			t.restartWatch()
		}
		t.observe(pod)
		if saved.Phase == observing { // Nothing was changed since, by this operator.
			t.origReq, t.origLim = t.memory()
			t.limitManaged = false
		}
		t.limitManaged = t.limitManaged || t.enforcing() && !t.fixed()
		return t
	}
	now := r.Now()
	t = &tracker{r: r, policy: key, pod: pod, spec: p.Spec, reaction: initialReaction, lastSeen: now, recorder: diagnose.NewRecorder(diagnosePeriod),
		decision: saved.Decision, decidedAt: timeOf(saved.DecidedAt), guarded: guard.Closed,
		advisor: policy.NewAdvisor(p.Spec.Window.Duration, now), state: machine.State{Phase: machine.Stable, Since: now}}
	t.configure()
	if st := findStatus(pod, p.Spec.ContainerName); st != nil {
		t.restarts = st.RestartCount
	}
	if saved.Restarts != nil { // The container may have been killed while no operator was running.
		t.restarts = min(t.restarts, *saved.Restarts)
	}
	t.settled = t.restarts
	t.origReq, t.origLim = t.memory()
	if saved.OriginalRequest != nil && saved.Phase != observing {
		t.origReq = saved.OriginalRequest.Value()
		if saved.OriginalLimit != nil {
			t.origLim = saved.OriginalLimit.Value()
		}
		t.limitManaged = saved.LimitManaged
		t.state = machine.State{
			Phase: machine.Phase(saved.Phase), Reason: saved.Reason, Since: timeOf(saved.Since), NotBefore: timeOf(saved.NotBefore),
			ShrunkAt: timeOf(saved.ShrunkAt), Growing: saved.Growing, Failures: int(saved.Failures), Regrowths: int(saved.Regrowths),
			ShrinkAfter: timeOf(saved.ShrinkAfter),
		}
		if saved.Previous != nil && saved.Target != nil {
			t.state.Target, t.state.Previous = saved.Target.Value(), saved.Previous.Value()
		}
		if t.state.Phase == machine.Stable {
			t.state.Reason = "" // It told what the pod waited for at the time.
		}
	}
	t.limitManaged = t.limitManaged || t.enforcing() && !t.fixed()
	r.mu.Lock()
	r.trackers[pod.UID] = t
	r.mu.Unlock()
	initSeries(key.Namespace, key.Name)
	return t
}

func (t *tracker) shrinking() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state.Shrinking()
}

// start begins the usage watch once.
func (t *tracker) start(ctx context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancel != nil {
		return
	}
	watchCtx, cancel := context.WithCancel(ctx)
	t.cancel = cancel
	go t.watch(watchCtx)
}

// keepOnly stops trackers of this policy whose pod is gone or no longer managed.
func (r *Reconciler) keepOnly(key types.NamespacedName, keep map[types.UID]bool) {
	r.mu.Lock()
	var gone []*tracker
	for uid, t := range r.trackers {
		if t.policy == key && !keep[uid] {
			gone = append(gone, t)
			delete(r.trackers, uid)
		}
	}
	r.mu.Unlock()
	for _, t := range gone {
		t.stop()
	}
	r.savings.keepOnly(key, keep)
}

func (r *Reconciler) saveStatus(ctx context.Context, p *reclaimv1.ReclaimPolicy, states []reclaimv1.PodState, total int, failed map[string]error, guarded guard.State, selectorErr error) error {
	next := p.DeepCopy()
	next.Status.ObservedGeneration = p.Generation
	next.Status.MatchedPods, next.Status.ManagedPods = int32(total), 0
	next.Status.Pods, next.Status.Guard = states, r.guardStatus(p, guarded)
	var saved int64
	refused, silent, blocked := 0, 0, 0
	for _, s := range states {
		switch {
		case s.Phase == "Refused":
			refused++
			continue
		case s.Phase == restoring:
			continue
		case s.Message != "":
			silent++
		default:
			next.Status.ManagedPods++
		}
		if growthBlocked(s, p.Spec.ResizeTimeout.Duration, r.Now()) {
			blocked++
		}
		if s.Request != nil && s.OriginalRequest != nil {
			saved += max(0, s.OriginalRequest.Value()-s.Request.Value())
		}
	}
	next.Status.ReservedSaved = bytesQuantity(saved)
	set := func(kind string, ok bool, reason, message string) {
		status := metav1.ConditionFalse
		if ok {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&next.Status.Conditions, metav1.Condition{Type: kind, Status: status, Reason: reason,
			Message: message, ObservedGeneration: p.Generation})
	}
	refusedToRestore := 0
	for _, err := range failed {
		if restoreReason(err) != restorePending {
			refusedToRestore++
		}
	}
	switch {
	case r.oldCRD.Load():
		set("Ready", false, "CRDOutdated", errOldCRD.Error())
	case selectorErr != nil:
		set("Ready", false, "InvalidSelector", selectorErr.Error())
	case total == 0:
		set("Ready", false, "NoPods", "no running pod matches the selector")
	case total > maxPods:
		set("Ready", false, "TooManyPods", fmt.Sprintf("only %d of %d pods are managed; split them between several policies", maxPods, total))
	case refused+silent > 0:
		set("Ready", false, "SomePodsUnmanaged", fmt.Sprintf("%d refused, %d with an unreachable agent; see status.pods", refused, silent))
	default:
		set("Ready", true, "AllPodsManaged", "every matching pod is managed")
	}
	set("GrowthBlocked", blocked > 0, map[bool]string{true: "GrowthNotApplied", false: "None"}[blocked > 0],
		fmt.Sprintf("%d pods are waiting for more memory", blocked))
	set("RestoreFailed", refusedToRestore > 0, map[bool]string{true: "NotRestored", false: "None"}[refusedToRestore > 0],
		fmt.Sprintf("%d pods cannot get their original size back; see status.pods", refusedToRestore))

	// Phase changes are saved at once. Drifting numbers are saved now and then, so a large
	// policy does not write to the API server on every sync.
	key := client.ObjectKeyFromObject(p)
	r.mu.Lock()
	due := r.Now().Sub(r.statusAt[key]) >= statusInterval
	r.mu.Unlock()
	if apiequality.Semantic.DeepEqual(p.Status, next.Status) || (!due && samePhases(&p.Status, &next.Status)) {
		return nil
	}
	saves := func() int { // Pods whose limit may change once this is saved.
		n := 0
		for _, s := range next.Status.Pods {
			if s.LimitManaged {
				n++
			}
		}
		return n
	}
	want := saves()
	if err := r.Status().Update(ctx, next); err != nil {
		return err
	}
	if want > 0 {
		// The answer replaced next. A CRD without the field drops it silently, and then these pods would wait
		// forever for it to be saved, with nobody growing them.
		old := saves() < want
		r.oldCRD.Store(old)
		if old {
			return errOldCRD
		}
	}
	r.mu.Lock()
	r.statusAt[key] = r.Now()
	r.mu.Unlock()
	return nil
}

func samePhases(a, b *reclaimv1.ReclaimPolicyStatus) bool {
	ready := func(s *reclaimv1.ReclaimPolicyStatus) string {
		if c := meta.FindStatusCondition(s.Conditions, "Ready"); c != nil {
			return c.Reason
		}
		return ""
	}
	return ready(a) == ready(b) && a.ObservedGeneration == b.ObservedGeneration && a.ManagedPods == b.ManagedPods && apiequality.Semantic.DeepEqual(a.Guard, b.Guard) &&
		slices.EqualFunc(a.Pods, b.Pods, func(x, y reclaimv1.PodState) bool {
			return x.UID == y.UID && x.Phase == y.Phase && x.Reason == y.Reason && x.LimitManaged == y.LimitManaged &&
				x.OriginalRequest != nil == (y.OriginalRequest != nil) && x.Request != nil == (y.Request != nil) &&
				(x.Request == nil || x.Request.Cmp(*y.Request) == 0)
		})
}

// restore puts back the original size of every pod this policy changed, except those that skip
// names. It goes by the status, not the selector, which may have changed since. One pod that cannot be
// restored does not keep the others from it. It returns what went wrong, by UID.
func (r *Reconciler) restore(ctx context.Context, p *reclaimv1.ReclaimPolicy, skip func(uid string) bool) map[string]error {
	failed := map[string]error{}
	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(podParallelism)
	for _, s := range p.Status.Pods {
		// A pod under observation was never changed, so a different size is someone else's choice.
		if s.OriginalRequest == nil || s.Phase == observing || skip(s.UID) {
			continue
		}
		g.Go(func() error {
			err := r.restorePod(ctx, p, s)
			if err == nil {
				return nil
			}
			if restoreReason(err) != restorePending {
				mRestoreFails.WithLabelValues(p.Namespace, p.Name).Inc()
				log.FromContext(ctx).Info("restoring failed", "pod", s.Name, "error", err.Error())
			}
			mu.Lock()
			defer mu.Unlock()
			failed[s.UID] = fmt.Errorf("restoring %s: %w", s.Name, err)
			return nil
		})
	}
	_ = g.Wait()
	return failed
}

// notApplied says that a pod's spec has its original size but its node has not applied it. problem is what
// the kubelet said, empty in the usual moment before it gets to it.
type notApplied struct{ problem string }

func (e notApplied) Error() string {
	return "the node has not applied the original size yet: " + cmp.Or(e.problem, restorePending)
}

// restoreReason is one word for why a pod does not have its original size.
func restoreReason(err error) string {
	var waits notApplied
	if errors.As(err, &waits) {
		return cmp.Or(waits.problem, restorePending)
	}
	return "RestoreFailed"
}

// restorePod asks for a pod's original size, and returns nil once its node has applied it.
func (r *Reconciler) restorePod(ctx context.Context, p *reclaimv1.ReclaimPolicy, s reclaimv1.PodState) error {
	pod := &corev1.Pod{}
	if err := r.Live.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: s.Name}, pod); err != nil {
		return client.IgnoreNotFound(err)
	}
	c := findContainer(pod, p.Spec.ContainerName)
	if string(pod.UID) != s.UID || pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() || c == nil {
		return nil
	}
	request, limit := memoryOf(c.Resources)
	wantReq, wantLim := s.OriginalRequest.Value(), limit
	switch {
	case s.LimitManaged && s.OriginalLimit != nil:
		wantReq, wantLim = restoredSize(wantReq, s.OriginalLimit.Value(), limit)
	case limit > 0: // The pod's owner may have lowered it since.
		wantReq = min(wantReq, limit)
	}
	if request != wantReq || limit != wantLim {
		if wantLim == limit {
			wantLim = 0
		}
		if _, err := patchMemory(ctx, r.Client, pod, c.Name, wantReq, wantLim); err != nil {
			return client.IgnoreNotFound(err)
		}
		r.Recorder.Eventf(pod, p, corev1.EventTypeNormal, "Restoring", "Restore", "memory request set back to %s", bytesQuantity(wantReq))
		return notApplied{}
	}
	if applied, _, problem := resizeState(pod, c); !applied {
		return notApplied{problem}
	}
	return nil
}

// restoredSize is the size to leave a container with, given the limit it has now. A limit is never
// lowered here: the container may have grown into it with Follow, and nothing watches it any more. Nor can
// one be removed in place. Where request and limit were equal, and so the pod may be Guaranteed, they stay equal.
func restoredSize(originalRequest, originalLimit, limit int64) (int64, int64) {
	if limit <= originalLimit {
		return originalRequest, originalLimit
	}
	if originalRequest == originalLimit {
		return limit, limit
	}
	return originalRequest, max(limit, originalRequest)
}

// finalize restores pods before the policy goes away. After a minute of trying it gives up, so a
// broken pod cannot block deletion of the policy or its namespace.
func (r *Reconciler) finalize(ctx context.Context, p *reclaimv1.ReclaimPolicy) (ctrl.Result, error) {
	key := client.ObjectKeyFromObject(p)
	r.keepOnly(key, nil)
	if !controllerutil.ContainsFinalizer(p, finalizer) {
		return ctrl.Result{}, nil
	}
	r.mu.Lock()
	// Not since the deletion: no operator may have been running for a while.
	if r.deleting[key].IsZero() {
		r.deleting[key] = r.Now()
	}
	began := r.deleting[key]
	r.mu.Unlock()
	if failed := r.restore(ctx, p, func(string) bool { return false }); len(failed) > 0 {
		if r.Now().Sub(began) < restoreTimeout {
			for _, err := range failed {
				if restoreReason(err) != restorePending {
					return ctrl.Result{RequeueAfter: restoreRetry}, nil
				}
			}
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		err := errors.Join(slices.Collect(maps.Values(failed))...)
		log.FromContext(ctx).Error(err, "giving up on restoring pods")
		r.Recorder.Eventf(p, nil, corev1.EventTypeWarning, "RestoreFailed", "Restore", "%d pods do not have their original size back: %.800s", len(failed), err)
	}
	controllerutil.RemoveFinalizer(p, finalizer)
	if err := r.Update(ctx, p); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.forget(key) // A new policy may get this name before this one was seen to be gone.
	return ctrl.Result{}, nil
}
