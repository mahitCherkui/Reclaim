// Package controller connects the policy maths and the state machine to Kubernetes.
package controller

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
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
	"github.com/mahitCherkui/reclaim/operator/internal/machine"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

const (
	finalizer = "reclaim.dev/restore-memory"
	// podParallelism bounds agent calls per policy, not pods.
	podParallelism = 32
	statusInterval = 10 * time.Second
	restoreTimeout = time.Minute
	vpaCacheTime   = 30 * time.Second
	observing      = "Observing"
)

// Reconciler manages every ReclaimPolicy.
type Reconciler struct {
	client.Client
	Recorder   events.EventRecorder
	Dial       agent.Dialer
	Now        func() time.Time
	SyncPeriod time.Duration
	// Lifetime bounds the watch goroutines, which outlive single reconciles.
	Lifetime context.Context

	initOnce sync.Once
	mu       sync.Mutex // guards the maps below
	trackers map[types.UID]*tracker
	statusAt map[types.NamespacedName]time.Time
	vpas     map[string]vpaEntry // by namespace
	wakeups  chan event.GenericEvent
}

// +kubebuilder:rbac:groups=reclaim.dev,resources=reclaimpolicies,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=reclaim.dev,resources=reclaimpolicies/status,verbs=update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/resize,verbs=patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=list

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.wakeups = make(chan event.GenericEvent, 1024)
	return ctrl.NewControllerManagedBy(mgr).
		For(&reclaimv1.ReclaimPolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.policiesFor)).
		WatchesRawSource(source.Channel(r.wakeups, &handler.EnqueueRequestForObject{})).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: 8}).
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
		r.vpas = map[string]vpaEntry{}
	})
	var p reclaimv1.ReclaimPolicy
	if err := r.Get(ctx, req.NamespacedName, &p); err != nil {
		if apierrors.IsNotFound(err) {
			r.keepOnly(req.NamespacedName, nil)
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

	pods, err := r.runningPods(ctx, &p)
	if err != nil {
		return ctrl.Result{}, err
	}
	blockers, err := r.findBlockers(ctx, &p)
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
		reason, message := blockers(pod)
		if reason == "" {
			reason, message = unsupported(pod, &p.Spec)
		}
		if reason != "" {
			states[i] = r.refuse(&p, pod, saved[string(pod.UID)], reason, message)
			continue
		}
		keep[pod.UID] = true
		_, known := saved[string(pod.UID)]
		fresh = fresh || !known || saved[string(pod.UID)].OriginalRequest == nil
		managed[i] = r.track(&p, pod, saved[string(pod.UID)])
	}
	r.keepOnly(req.NamespacedName, keep)

	// In Observe mode every pod gets its original size back. In Enforce mode only those that this
	// policy no longer manages do, because nothing would grow them any more.
	if err := r.restore(ctx, &p, func(uid string) bool {
		return p.Spec.Mode == reclaimv1.ModeEnforce && keep[types.UID(uid)]
	}); err != nil {
		return ctrl.Result{}, err
	}
	for i := range states {
		if managed[i] == nil { // Restored once. From now on its size is somebody else's choice.
			states[i].OriginalRequest, states[i].OriginalLimit = nil, nil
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
		if shrinking.Add(1) <= p.Spec.MaxConcurrentShrinks {
			return true
		}
		shrinking.Add(-1)
		return false
	}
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
				t.start(r.Lifetime)
				t.tick(ctx, err, mayShrink)
			}
			states[i] = t.report(r.Now())
			return nil
		})
	}
	_ = g.Wait()

	if err := r.saveStatus(ctx, &p, states); err != nil {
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

func (r *Reconciler) runningPods(ctx context.Context, p *reclaimv1.ReclaimPolicy) ([]*corev1.Pod, error) {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.Selector)
	if err != nil || sel.Empty() {
		return nil, reconcile.TerminalError(fmt.Errorf("invalid selector: %w", err))
	}
	var list corev1.PodList
	if err := r.List(ctx, &list, client.InNamespace(p.Namespace), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, err
	}
	var out []*corev1.Pod
	for i := range list.Items {
		if pod := &list.Items[i]; pod.DeletionTimestamp.IsZero() && pod.Status.Phase == corev1.PodRunning {
			out = append(out, pod)
		}
	}
	slices.SortFunc(out, func(a, b *corev1.Pod) int { return compareStrings(a.Name, b.Name) })
	return out, nil
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

var vpaList = schema.GroupVersionKind{Group: "autoscaling.k8s.io", Version: "v1", Kind: "VerticalPodAutoscalerList"}

type vpaEntry struct {
	at     time.Time
	active map[string]string
}

// activeVPAs maps workload names to the VPA that may resize them. Answers are cached, because
// this runs on every sync and the VPA API may not even be installed.
func (r *Reconciler) activeVPAs(ctx context.Context, namespace string) (map[string]string, error) {
	r.mu.Lock()
	entry, ok := r.vpas[namespace]
	r.mu.Unlock()
	if ok && r.Now().Sub(entry.at) < vpaCacheTime {
		return entry.active, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(vpaList)
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil && !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("listing VerticalPodAutoscalers: %w", err)
	}
	active := map[string]string{}
	for _, v := range list.Items {
		mode, _, _ := unstructured.NestedString(v.Object, "spec", "updatePolicy", "updateMode")
		target, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "name")
		if mode != "Off" && target != "" {
			active[target] = v.GetName()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vpas[namespace] = vpaEntry{r.Now(), active}
	return active, nil
}

// findBlockers returns a check for pods that something else already manages.
func (r *Reconciler) findBlockers(ctx context.Context, p *reclaimv1.ReclaimPolicy) (func(*corev1.Pod) (string, string), error) {
	var policies reclaimv1.ReclaimPolicyList
	if err := r.List(ctx, &policies, client.InNamespace(p.Namespace)); err != nil {
		return nil, err
	}
	active, err := r.activeVPAs(ctx, p.Namespace)
	if err != nil {
		return nil, err
	}
	return func(pod *corev1.Pod) (string, string) {
		if name := active[ownerName(pod)]; name != "" {
			return "ManagedByVPA", fmt.Sprintf("VerticalPodAutoscaler %q also resizes this pod", name)
		}
		for i := range policies.Items {
			// The oldest policy wins; names break ties. Both operators' views agree on this.
			o := &policies.Items[i]
			if o.Name == p.Name || !matches(o, pod) {
				continue
			}
			if o.CreationTimestamp.Before(&p.CreationTimestamp) || (o.CreationTimestamp.Equal(&p.CreationTimestamp) && o.Name < p.Name) {
				return "ConflictingPolicy", fmt.Sprintf("ReclaimPolicy %q already selects this pod", o.Name)
			}
		}
		return "", ""
	}, nil
}

func (r *Reconciler) refuse(p *reclaimv1.ReclaimPolicy, pod *corev1.Pod, old reclaimv1.PodState, reason, message string) reclaimv1.PodState {
	if old.Phase != "Refused" || old.Reason != reason {
		mRefusals.WithLabelValues(p.Namespace, p.Name, reason).Inc()
		r.Recorder.Eventf(pod, p, corev1.EventTypeWarning, "ReclaimRefused", "Manage", "%s", message)
	}
	return reclaimv1.PodState{Name: pod.Name, UID: string(pod.UID), Phase: "Refused", Reason: reason, Message: message,
		OriginalRequest: old.OriginalRequest, OriginalLimit: old.OriginalLimit}
}

// track returns the pod's tracker, creating it from saved state after a restart.
func (r *Reconciler) track(p *reclaimv1.ReclaimPolicy, pod *corev1.Pod, saved reclaimv1.PodState) *tracker {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := client.ObjectKeyFromObject(p)
	if t := r.trackers[pod.UID]; t != nil && t.policy == key {
		t.mu.Lock()
		defer t.mu.Unlock()
		if !apiequality.Semantic.DeepEqual(t.spec, p.Spec) {
			t.spec = p.Spec
			t.history.SetWindow(p.Spec.Window.Duration)
			if t.rewatch != nil {
				t.rewatch()
			}
		}
		t.observe(pod)
		if !t.enforcing() && saved.Phase == observing {
			t.origReq, t.origLim = t.memory()
		}
		return t
	}
	now := r.Now()
	t := &tracker{r: r, policy: key, pod: pod, spec: p.Spec, reaction: initialReaction, lastSeen: now,
		history: policy.NewHistory(p.Spec.Window.Duration, now), state: machine.State{Phase: machine.Stable, Since: now}}
	if st := findStatus(pod, p.Spec.ContainerName); st != nil {
		t.restarts = st.RestartCount
	}
	t.origReq, t.origLim = t.memory()
	if saved.OriginalRequest != nil && saved.Phase != observing {
		t.origReq = saved.OriginalRequest.Value()
		if saved.OriginalLimit != nil {
			t.origLim = saved.OriginalLimit.Value()
		}
		t.state = machine.State{
			Phase: machine.Phase(saved.Phase), Reason: saved.Reason, Since: timeOf(saved.Since), NotBefore: timeOf(saved.NotBefore),
			ShrunkAt: timeOf(saved.ShrunkAt), Growing: saved.Growing, Failures: int(saved.Failures), Regrowths: int(saved.Regrowths),
		}
		if saved.Previous != nil && saved.Target != nil {
			t.state.Target, t.state.Previous = saved.Target.Value(), saved.Previous.Value()
		}
	}
	r.trackers[pod.UID] = t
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
}

func (r *Reconciler) saveStatus(ctx context.Context, p *reclaimv1.ReclaimPolicy, states []reclaimv1.PodState) error {
	next := p.DeepCopy()
	next.Status.ObservedGeneration = p.Generation
	next.Status.MatchedPods, next.Status.ManagedPods = int32(len(states)), 0
	next.Status.Pods = states
	var saved int64
	refused, silent, blocked := 0, 0, 0
	for _, s := range states {
		switch {
		case s.Phase == "Refused":
			refused++
			continue
		case s.Message != "":
			silent++
		default:
			next.Status.ManagedPods++
		}
		if s.Growing && s.Reason != "Pressure" && s.Reason != "GrowthPending" {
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
	switch {
	case len(states) == 0:
		set("Ready", false, "NoPods", "no running pod matches the selector")
	case refused+silent > 0:
		set("Ready", false, "SomePodsUnmanaged", fmt.Sprintf("%d refused, %d with an unreachable agent; see status.pods", refused, silent))
	default:
		set("Ready", true, "AllPodsManaged", "every matching pod is managed")
	}
	set("GrowthBlocked", blocked > 0, map[bool]string{true: "NodeCannotFitGrowth", false: "None"}[blocked > 0],
		fmt.Sprintf("%d pods are waiting for more memory", blocked))

	// Phase changes are saved at once. Drifting numbers are saved now and then, so a large
	// policy does not write to the API server on every sync.
	key := client.ObjectKeyFromObject(p)
	r.mu.Lock()
	due := r.Now().Sub(r.statusAt[key]) >= statusInterval
	r.mu.Unlock()
	if apiequality.Semantic.DeepEqual(p.Status, next.Status) || (!due && samePhases(&p.Status, &next.Status)) {
		return nil
	}
	if err := r.Status().Update(ctx, next); err != nil {
		return err
	}
	r.mu.Lock()
	r.statusAt[key] = r.Now()
	r.mu.Unlock()
	return nil
}

func samePhases(a, b *reclaimv1.ReclaimPolicyStatus) bool {
	return a.ObservedGeneration == b.ObservedGeneration && a.ManagedPods == b.ManagedPods &&
		slices.EqualFunc(a.Pods, b.Pods, func(x, y reclaimv1.PodState) bool {
			return x.UID == y.UID && x.Phase == y.Phase && x.Reason == y.Reason && x.Request != nil == (y.Request != nil) &&
				(x.Request == nil || x.Request.Cmp(*y.Request) == 0)
		})
}

// restore puts back the original size of every pod this policy changed, except those that skip
// names. It goes by the status, not the selector, which may have changed since.
func (r *Reconciler) restore(ctx context.Context, p *reclaimv1.ReclaimPolicy, skip func(uid string) bool) error {
	for _, s := range p.Status.Pods {
		// A pod under observation was never changed, so a different size is someone else's choice.
		if s.OriginalRequest == nil || s.Phase == observing || skip(s.UID) {
			continue
		}
		pod := &corev1.Pod{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: s.Name}, pod); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if string(pod.UID) != s.UID || pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		c := findContainer(pod, p.Spec.ContainerName)
		if c == nil {
			continue
		}
		request, limit := memoryOf(c.Resources)
		wantReq, wantLim := s.OriginalRequest.Value(), int64(0)
		if s.OriginalLimit != nil {
			wantLim = s.OriginalLimit.Value()
		}
		if request == wantReq && limit == wantLim {
			continue
		}
		if wantLim == 0 { // A limit cannot be removed in place. Keep the current one.
			wantLim = limit
		}
		if request == wantReq && limit == wantLim {
			continue
		}
		if _, err := patchMemory(ctx, r.Client, pod, c.Name, wantReq, wantLim, false); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("restoring %s: %w", pod.Name, err)
		}
		r.Recorder.Eventf(pod, p, corev1.EventTypeNormal, "Restored", "Restore", "memory request restored to %s", s.OriginalRequest.String())
	}
	return nil
}

// finalize restores pods before the policy goes away. After a minute of failures it gives up,
// so a broken pod cannot block deletion of the policy or its namespace.
func (r *Reconciler) finalize(ctx context.Context, p *reclaimv1.ReclaimPolicy) (ctrl.Result, error) {
	r.keepOnly(client.ObjectKeyFromObject(p), nil)
	if !controllerutil.ContainsFinalizer(p, finalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.restore(ctx, p, func(string) bool { return false }); err != nil {
		if r.Now().Sub(p.DeletionTimestamp.Time) < restoreTimeout {
			return ctrl.Result{}, err
		}
		log.FromContext(ctx).Error(err, "giving up on restoring pods")
		r.Recorder.Eventf(p, nil, corev1.EventTypeWarning, "RestoreFailed", "Restore", "some pods keep their current size: %v", err)
	}
	controllerutil.RemoveFinalizer(p, finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, p))
}
