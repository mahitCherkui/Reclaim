package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

func observe(s *reclaimv1.ReclaimPolicySpec) { s.Mode = reclaimv1.ModeObserve }

func follow(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = reclaimv1.LimitFollow }

func enforce(s *reclaimv1.ReclaimPolicySpec) { s.Mode = reclaimv1.ModeEnforce }

// outside changes a pod's memory like an administrator would. 0 leaves a value alone.
func (h *harness) outside(name string, request, limit int64) {
	h.Helper()
	pod := h.pod(name)
	r := &pod.Spec.Containers[0].Resources
	if request > 0 {
		r.Requests["memory"] = *bytesQuantity(request * mib)
	}
	if limit > 0 {
		r.Limits["memory"] = *bytesQuantity(limit * mib)
	}
	pod.Generation++
	if err := h.c.Update(h.ctx, pod); err != nil {
		h.Fatal(err)
	}
}

func refusal() error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "a", errors.New("exceeded quota"))
}

// While observing, the present size is noted as the original, but that is no promise to restore it. An
// operator that dies right after the first patch must not make the next one take the small size for the original.
func TestTheOriginalSizeSurvivesTheSwitchFromObserveToEnforce(t *testing.T) {
	t.Parallel()
	h, _ := one(t, observe)
	h.run(14, true)
	h.edit(enforce)
	for range 20 { // Until the first patch, and not one step further.
		if len(h.seen()) > 0 {
			break
		}
		if s := h.state("a"); s.Phase == observing {
			h.wantPatches()
		}
		h.r.statusAt = map[client.ObjectKey]time.Time{}
		h.reconcile()
	}
	h.wantPatches(shrunk)
	h.startOperator()
	h.agent("10.0.0.1", 200*mib, 0)
	h.kubelet()
	h.run(2, true)
	if s := h.state("a"); s.OriginalRequest.Value() != 1024*mib {
		t.Fatalf("original size lost: %+v", s)
	}
	h.edit(observe)
	h.run(3, true)
	h.wantPatches(shrunk, "a 1024 1024")
}

func TestTheFirstEnforcingReconcileOnlySaves(t *testing.T) {
	t.Parallel()
	h, _ := one(t, observe)
	h.run(14, true)
	h.edit(enforce)
	h.reconcile()
	h.wantPatches()
	if s := h.state("a"); s.Phase != "Stable" || s.OriginalRequest.Value() != 1024*mib {
		t.Errorf("state %+v", s)
	}
}

// Growths, too, wait until it is saved that Follow changes the limit.
func TestFollowIsSavedBeforeTheLimitMoves(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.edit(follow)
	h.reconcile()
	h.wantPatches(shrunk)
	if s := h.state("a"); !s.LimitManaged {
		t.Errorf("state %+v", s)
	}
}

func TestAShrinkDoesNotOverwriteAnotherChange(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	moved := false
	h.refuse = func(string) error { // Somebody else is faster by a moment.
		if !moved {
			moved = true
			h.outside("a", 900, 0)
		}
		return nil
	}
	h.run(12, true)
	h.wantPatches()
	if r := h.pod("a").Spec.Containers[0].Resources.Requests.Memory().Value(); r != 900*mib {
		t.Errorf("request is %d MiB, want the 900 somebody else chose", r/mib)
	}
}

func TestARefusedShrinkIsNotUndone(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	patches := 0
	h.refuse = func(string) error { patches++; return refusal() }
	h.run(11, true)
	if patches != 1 {
		t.Errorf("%d patches, want only the refused one", patches)
	}
}

func TestGrowthNeverLowersALargerRequest(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk)
	h.watching(a)
	h.outside("a", 1000, 0) // The operator has not seen this yet.
	a.burst(230 * mib)
	h.eventually("the new size to be noticed", func() bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		for _, tr := range h.r.trackers {
			tr.mu.Lock()
			defer tr.mu.Unlock()
			return tr.size() == 1000*mib
		}
		return false
	})
	h.wantPatches(shrunk)
}

func TestAnOutsideResizeMovesTheWatermark(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.watching(a)
	h.outside("a", 500, 0)
	h.reconcile()
	h.eventually("a new watermark", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, mark := range a.watchers {
			if mark == 400*mib {
				return true
			}
		}
		return false
	})
}

// An operator can die between a patch and saving it. If the node then cannot apply the smaller size,
// nobody is left who would undo it.
func TestAForgottenShrinkThatIsNeverAppliedIsTakenBack(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(3, true)
	h.outside("a", 300, 0) // As if by an earlier operator. The node applies nothing.
	h.run(30, false)
	h.wantPatches("a 1024 1024")
}

func TestARefusedRecoveryDoesNotSpin(t *testing.T) {
	t.Parallel()
	for name, reason := range map[string]func(h *harness, a *fakeAgent){
		"agent lost": func(h *harness, a *fakeAgent) { a.set(func() { a.down = true }); h.advance(time.Minute) },
		"killed":     func(h *harness, _ *fakeAgent) { h.kill("a") },
	} {
		h, a := one(t, nil)
		h.run(14, true)
		h.wantPatches(shrunk)
		tries := 0
		h.refuse = func(string) error { tries++; return refusal() }
		reason(h, a)
		h.r.wakeups = make(chan event.GenericEvent, 100)
		for range 50 { // Time stands still.
			h.reconcile()
		}
		if n := len(h.r.wakeups); tries != 1 || n > 1 {
			t.Errorf("%s: %d patches and %d wakeups at one moment, want one", name, tries, n)
		}
		for range 120 {
			h.reconcile()
			h.advance(time.Second)
		}
		if tries < 4 || tries > 15 {
			t.Errorf("%s: %d patches in two minutes, want a growing wait up to 30 s", name, tries)
		}
		h.allowAll()
		h.run(31, true)
		if got := h.seen(); len(got) < 2 || got[1] != "a 1024 1024" {
			t.Errorf("%s: patches %v", name, got)
		}
	}
}

func TestARejectedGrowthIsForgottenOnceItIsNotNeeded(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.watching(a)
	h.refuse = func(string) error { return refusal() }
	a.burst(300 * mib)
	h.eventually("the refusal", func() bool { h.reconcile(); return h.state("a").Reason == "GrowthRejected" })
	h.allowAll()
	a.set(func() { a.live = 200 * mib })
	h.run(70, true)
	if s := h.state("a"); s.Reason == "GrowthRejected" {
		t.Errorf("state %+v", s)
	}
}

// The API server accepts a restore that the node then has no room for.
func TestRestoredMeansAppliedByTheNode(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.edit(observe)
	h.reconcile()
	h.wantPatches(shrunk, "a 1024 1024")
	pod := h.pod("a")
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: corev1.PodReasonDeferred}}
	if err := h.c.Status().Update(h.ctx, pod); err != nil {
		t.Fatal(err)
	}
	h.run(20, false)
	if s := h.state("a"); s.Phase != restoring || s.Reason != "ResizeDeferred" || s.OriginalRequest.Value() != 1024*mib {
		t.Errorf("state %+v", s)
	}
	condition := func() metav1.ConditionStatus {
		for _, c := range h.policy("p").Status.Conditions {
			if c.Type == "RestoreFailed" {
				return c.Status
			}
		}
		return ""
	}
	if condition() != metav1.ConditionTrue {
		t.Error("the condition RestoreFailed does not show it")
	}
	h.run(3, true)
	if s := h.state("a"); s.Phase != observing || condition() != metav1.ConditionFalse {
		t.Errorf("after it was applied: %+v", s)
	}
}

// The cache can still show the size from before the operator's own shrink.
func TestRestoringLooksAtTheAPIServer(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	stale := h.pod("a")
	h.run(14, true)
	h.r.Client = staleReader{h.c, stale}
	h.edit(observe)
	h.r.keepOnly(client.ObjectKey{Namespace: "ns", Name: "p"}, nil)
	failed := h.r.restore(h.ctx, h.policy("p"), func(string) bool { return false })
	h.wantPatches(shrunk, "a 1024 1024")
	if len(failed) != 1 {
		t.Errorf("%v, want it to wait for the node", failed)
	}
}

type staleReader struct {
	client.Client
	pod *corev1.Pod
}

func (s staleReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if p, ok := obj.(*corev1.Pod); ok {
		s.pod.DeepCopyInto(p)
		return nil
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

func TestFixedKeepsALimitThatWasChangedMeanwhile(t *testing.T) {
	t.Parallel()
	for _, limit := range []int64{2048, 700} {
		h, a := one(t, nil)
		h.run(14, true)
		h.outside("a", 0, limit)
		h.run(2, true)
		h.watching(a)
		a.burst(230 * mib)
		h.eventually("a growth", func() bool { return len(h.seen()) == 2 })
		h.kubelet()
		h.edit(observe)
		h.run(3, true)
		if got := h.pod("a").Spec.Containers[0].Resources; got.Limits.Memory().Value() != limit*mib || got.Requests.Memory().Value() != min(1024, limit)*mib {
			t.Errorf("limit %d: %v", limit, got)
		}
	}
}

// Whoever writes a policy must not be able to raise what the pod's owner allowed.
func TestFollowStaysWithinTheOriginalLimit(t *testing.T) {
	t.Parallel()
	h, a := one(t, func(s *reclaimv1.ReclaimPolicySpec) { follow(s); s.MaxMemory = *bytesQuantity(64 << 30) })
	h.run(16, true)
	h.watching(a)
	a.burst(1000 * mib)
	h.eventually("a growth", func() bool { return len(h.seen()) == 2 })
	h.wantPatches("a 263 263", "a 1024 1024")
}

func TestABrokenSelectorGivesMemoryBackAndSaysSo(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.edit(func(s *reclaimv1.ReclaimPolicySpec) {
		s.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "app", Operator: "in", Values: []string{"x"}}}
	})
	h.run(3, true)
	h.wantPatches(shrunk, "a 1024 1024")
	for _, c := range h.policy("p").Status.Conditions {
		if c.Type == "Ready" && c.Reason != "InvalidSelector" {
			t.Errorf("condition %+v", c)
		}
	}
}

func TestUnlistableAutoscalersStopShrinksOnly(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk)
	h.listErr = errors.New("the VPA webhook is down")
	h.advance(time.Hour)
	h.reconcile()
	h.watching(a)
	a.burst(400 * mib)
	h.eventually("a growth", func() bool { return len(h.seen()) == 2 })
	a.burst(200 * mib)
	h.run(120, true)
	if got := h.seen(); len(got) != 2 {
		t.Errorf("patches %v", got)
	}
	h.listErr = nil
	h.run(120, true)
	if got := h.seen(); len(got) != 3 {
		t.Errorf("patches %v, want a shrink once they can be listed", got)
	}
}

// Helm does not update CRDs. An operator on an old one must say so, not wait in silence.
func TestAnOldCRDIsReported(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk) // By an operator that knew nothing of the field.
	h.oldCRD = true
	h.edit(follow)
	reconcile := func() error {
		_, err := h.r.Reconcile(h.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "ns", Name: "p"}})
		return err
	}
	ready := func() *metav1.Condition {
		var p reclaimv1.ReclaimPolicy
		if err := h.c.Get(h.ctx, client.ObjectKey{Namespace: "ns", Name: "p"}, &p); err != nil {
			t.Fatal(err)
		}
		return meta.FindStatusCondition(p.Status.Conditions, "Ready")
	}
	for range 3 {
		if err := reconcile(); !errors.Is(err, errOldCRD) {
			t.Fatalf("err %v", err)
		}
	}
	if c := ready(); c == nil || c.Reason != "CRDOutdated" {
		t.Errorf("condition %+v", c)
	}
	h.oldCRD = false // The CRD was applied.
	for range 3 {
		if err := reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if c := ready(); c == nil || c.Reason != "AllPodsManaged" || !h.state("a").LimitManaged {
		t.Errorf("condition %+v, state %+v", c, h.state("a"))
	}
}
