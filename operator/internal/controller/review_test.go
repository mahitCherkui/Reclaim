package controller

// Tests for faults that reviewers found.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
	"github.com/mahitCherkui/reclaim/operator/internal/agent"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

func (h *harness) pod(name string) *corev1.Pod {
	h.Helper()
	pod := &corev1.Pod{}
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: name}, pod); err != nil {
		h.Fatal(err)
	}
	return pod
}

func (h *harness) policy(name string) *reclaimv1.ReclaimPolicy {
	h.Helper()
	p := &reclaimv1.ReclaimPolicy{}
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: name}, p); err != nil {
		h.Fatal(err)
	}
	return p
}

func (h *harness) edit(change func(*reclaimv1.ReclaimPolicySpec)) {
	h.Helper()
	p := h.policy("p")
	change(&p.Spec)
	if err := h.c.Update(h.ctx, p); err != nil {
		h.Fatal(err)
	}
}

// refusing rejects every resize of one pod, like an exhausted quota.
func (h *harness) refusing(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refuse = func(pod string) error {
		if pod == name {
			return errors.New("exceeded quota")
		}
		return nil
	}
}

func (h *harness) allowAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refuse = nil
}

func two(t *testing.T, change func(*reclaimv1.ReclaimPolicySpec)) (h *harness, a, b *fakeAgent) {
	h = newHarness(t, testPolicy(change), testPod("a", "1.1.1.1", "1Gi", "1Gi"), testPod("b", "1.1.1.2", "1Gi", "1Gi"))
	a, b = h.agent("1.1.1.1", 200*mib, 700*mib), h.agent("1.1.1.2", 200*mib, 700*mib)
	h.run(20, true)
	if n := len(h.seen()); n != 2 {
		t.Fatalf("%d of 2 pods shrank", n)
	}
	h.patches = nil
	return h, a, b
}

func TestDeletionRestoresTheOtherPodsIfOneFails(t *testing.T) {
	t.Parallel()
	h, _, _ := two(t, nil)
	h.refusing("a")
	if err := h.c.Delete(h.ctx, h.policy("p")); err != nil {
		t.Fatal(err)
	}
	h.advance(time.Hour) // No operator was running for a while. That is no reason to give up at once.
	h.reconcile()
	h.wantPatches("b 1024 1024")
	if len(h.policy("p").Finalizers) == 0 {
		t.Fatal("gave up after one attempt")
	}
	h.allowAll()
	h.advance(5 * time.Second)
	h.reconcile()
	h.wantPatches("b 1024 1024", "a 1024 1024")
}

func TestDeletionGivesUpAfterAMinute(t *testing.T) {
	t.Parallel()
	h, _, _ := two(t, nil)
	h.refusing("a")
	if err := h.c.Delete(h.ctx, h.policy("p")); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.advance(restoreTimeout)
	drain(h)
	h.reconcile()
	if got := drain(h); !strings.Contains(got, "RestoreFailed") || !strings.Contains(got, "restoring a") {
		t.Errorf("events %q", got)
	}
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, &reclaimv1.ReclaimPolicy{}); err == nil {
		t.Error("the policy still exists")
	}
}

// A pod that cannot be restored must be remembered, and must not keep its policy from working.
func TestAFailedRestoreHoldsUpNobodyElse(t *testing.T) {
	t.Parallel()
	h, _, b := two(t, nil)
	pod := h.pod("a")
	pod.Labels = map[string]string{"app": "gone"}
	if err := h.c.Update(h.ctx, pod); err != nil {
		t.Fatal(err)
	}
	h.refusing("a")
	b.set(func() { b.down = true })
	h.run(40, true)
	h.wantPatches("b 1024 1024") // b's agent is lost, so b gets its memory back.
	s := h.state("a")
	if s.Phase != restoring || s.OriginalRequest == nil || s.OriginalRequest.Value() != 1024*mib {
		t.Fatalf("a: %+v", s)
	}
	if !meta.IsStatusConditionTrue(h.policy("p").Status.Conditions, "RestoreFailed") {
		t.Error("no condition says so")
	}
	h.startOperator()
	h.refuse = nil
	h.run(3, true)
	if got := h.seen(); got[len(got)-1] != "a 1024 1024" {
		t.Errorf("patches %v", got)
	}
	if meta.IsStatusConditionTrue(h.policy("p").Status.Conditions, "RestoreFailed") {
		t.Error("the condition stayed")
	}
}

func TestSwitchingToObserveRetriesAFailedRestore(t *testing.T) {
	t.Parallel()
	h, _, _ := two(t, nil)
	h.refusing("a")
	h.edit(func(s *reclaimv1.ReclaimPolicySpec) { s.Mode = reclaimv1.ModeObserve })
	h.run(3, true)
	if s := h.state("a"); s.Phase != restoring || s.OriginalRequest.Value() != 1024*mib {
		t.Fatalf("a: %+v", s)
	}
	h.allowAll()
	h.run(2, true)
	h.wantPatches("b 1024 1024", "a 1024 1024")
	if s := h.state("a"); s.Phase != observing {
		t.Errorf("a: %+v", s)
	}
}

// Another policy may take a pod over only once it has its original size back.
func TestHandoverKeepsTheOriginalSize(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk)
	older := testPolicy(nil)
	older.Name, older.CreationTimestamp = "older", metav1.Unix(1, 0)
	if err := h.c.Create(h.ctx, older); err != nil {
		t.Fatal(err)
	}
	reconcile := func(name string) reclaimv1.PodState {
		if _, err := h.r.Reconcile(h.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: name}}); err != nil {
			t.Fatal(err)
		}
		return h.policy(name).Status.Pods[0]
	}
	if s := reconcile("older"); s.Reason != "HandoverPending" {
		t.Fatalf("taken over early: %+v", s)
	}
	h.reconcile()
	h.kubelet()
	h.wantPatches(shrunk, "a 1024 1024")
	if s := reconcile("older"); s.Reason != "HandoverPending" {
		t.Fatalf("taken over before it was known to be restored: %+v", s)
	}
	h.reconcile()
	reconcile("older")
	if s := reconcile("older"); s.OriginalRequest == nil || s.OriginalRequest.Value() != 1024*mib {
		t.Errorf("after the handover: %+v", s)
	}
}

// In Observe mode nothing has to be given back, so the pod changes hands at once.
func TestTheOldPolicyStopsWatching(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testPolicy(func(s *reclaimv1.ReclaimPolicySpec) { s.Mode = reclaimv1.ModeObserve }), testPod("a", "1.1.1.1", "512Mi", "1Gi"))
	a := h.agent("1.1.1.1", 200*mib, 100*mib)
	h.run(3, true)
	h.eventually("a watch", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return len(a.watchers) == 1 })
	older := testPolicy(nil)
	older.Name, older.CreationTimestamp = "older", metav1.Unix(1, 0)
	if err := h.c.Create(h.ctx, older); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := h.r.Reconcile(h.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "older"}}); err != nil {
			t.Fatal(err)
		}
	}
	h.eventually("one watch, by the new policy", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, mark := range a.watchers {
			return len(a.watchers) == 1 && mark > 0
		}
		return false
	})
}

func (h *harness) kill(name string) {
	h.Helper()
	pod := h.pod(name)
	pod.Status.ContainerStatuses[0].RestartCount++
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}
	if err := h.c.Status().Update(h.ctx, pod); err != nil {
		h.Fatal(err)
	}
}

func TestAnOOMKillWhileNoOperatorRanIsNoticed(t *testing.T) {
	t.Parallel()
	h, _ := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = reclaimv1.LimitFollow })
	h.run(26, true)
	h.wantPatches("a 263 263")
	h.kill("a")
	h.startOperator()
	h.run(2, true)
	h.wantPatches("a 263 263", "a 1024 1024")
}

func TestMemoryOwedAfterAnOOMKillIsAskedForAgain(t *testing.T) {
	t.Parallel()
	h, _ := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = reclaimv1.LimitFollow })
	h.run(14, true)
	h.refusing("a")
	h.kill("a")
	h.run(3, true)
	h.wantPatches("a 263 263")
	h.allowAll()
	h.run(1, true)
	h.wantPatches("a 263 263", "a 1024 1024")
}

func TestFixedLeavesTheLimitAlone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ limit, want, grown string }{
		"higher than maxMemory": {"2Gi", "a 263 2048", "a 1024 2048"},
		"lower than maxMemory":  {"768Mi", "a 263 768", "a 768 768"},
		"none":                  {"", "a 263 0", "a 1024 0"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := testPod("a", "1.1.1.1", "768Mi", "2Gi")
			if c.limit == "" {
				pod.Spec.Containers[0].Resources.Limits = nil
			} else {
				pod.Spec.Containers[0].Resources.Limits["memory"] = resource.MustParse(c.limit)
			}
			pod.Status.ContainerStatuses[0].Resources = pod.Spec.Containers[0].Resources.DeepCopy()
			h := newHarness(t, testPolicy(nil), pod)
			a := h.agent("1.1.1.1", 200*mib, 300*mib)
			h.run(14, true)
			h.wantPatches(c.want)
			h.watching(a)
			a.burst(1000 * mib)
			h.eventually("a growth", func() bool { return len(h.seen()) == 2 })
			h.wantPatches(c.want, c.grown)
		})
	}
}

func TestRestoredSize(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ request, limit, now, wantRequest, wantLimit int64 }{
		{512, 1024, 1024, 512, 1024},
		{512, 1024, 300, 512, 1024},
		{1024, 1024, 300, 1024, 1024},
		{1024, 1024, 3000, 3000, 3000}, // Grown with Follow, and Guaranteed.
		{512, 1024, 3000, 512, 3000},
		{512, 0, 0, 512, 0},
		{512, 0, 700, 512, 700}, // A limit cannot be removed.
	} {
		if r, l := restoredSize(c.request, c.limit, c.now); r != c.wantRequest || l != c.wantLimit {
			t.Errorf("%+v: got %d, %d", c, r, l)
		}
	}
}

// 600 MiB of page cache are no reason to reserve memory, or to purge in vain.
func TestPageCache(t *testing.T) {
	t.Parallel()
	setup := func(limit reclaimv1.LimitPolicy) (*harness, *fakeAgent) {
		h := newHarness(t, testPolicy(func(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = limit }), testPod("a", "1.1.1.1", "1Gi", "1Gi"))
		a := h.agent("1.1.1.1", 200*mib, 100*mib)
		a.file = 600 * mib
		h.run(20, true)
		return h, a
	}
	h, a := setup(reclaimv1.LimitFixed)
	h.wantPatches(shrunk)
	h.watching(a)
	a.mu.Lock()
	for ch, w := range a.wants {
		if !w.WorkingSet {
			t.Error("asked to be told about page cache")
		}
		ch <- agent.Event{Current: 830 * mib, InactiveFile: 600 * mib, Above: true}
	}
	a.mu.Unlock()
	h.eventually("a growth for what is needed only", func() bool { got := h.seen(); return len(got) == 2 && got[1] < "a 5" })

	h, a = setup(reclaimv1.LimitFollow)
	h.wantPatches()
	if len(a.purges) != 0 {
		t.Error("purged although even that could not have made room")
	}
	if s := h.state("a"); s.Reason != "UsageAboveTarget" {
		t.Errorf("state %+v", s)
	}
}

func TestPageCacheInUseIsKept(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	a.active = 700 * mib
	h.run(30, true)
	h.wantPatches()
	if s := h.state("a"); s.Reason != "PageCacheInUse" {
		t.Errorf("state %+v", s)
	}
	a.set(func() { a.active = 0 })
	h.run(30, true)
	if len(h.seen()) == 0 {
		t.Error("no shrink after the cache was gone")
	}
}

func TestNoShrinkWhileSwapping(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	a.swap = 50 * mib
	h.run(30, true)
	h.wantPatches()
	if s := h.state("a"); s.Reason != "Swapping" {
		t.Errorf("state %+v", s)
	}
}

func TestNoShrinkOnANodeUnderPressure(t *testing.T) {
	t.Parallel()
	node := testNode("n1", "8Gi")
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: "True"}, {Type: corev1.NodeMemoryPressure, Status: "True"}}
	if _, err := TrimNode(node); err != nil { // as the cache does
		t.Fatal(err)
	}
	h := newHarness(t, testPolicy(nil), node, podOn("n1", "a", "1.1.1.1"))
	h.r.MaxNodeSavingsPercent = 50
	h.agent("1.1.1.1", 200*mib, 700*mib)
	h.run(20, true)
	h.wantPatches()
	if s := h.state("a"); s.Reason != "NodeUnderPressure" {
		t.Errorf("state %+v", s)
	}
}

func TestAPodThatMustWaitTakesNoSlot(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testPolicy(nil), testPod("a", "1.1.1.1", "1Gi", "1Gi"), testPod("b", "1.1.1.2", "1Gi", "1Gi"))
	a := h.agent("1.1.1.1", 200*mib, 700*mib)
	h.agent("1.1.1.2", 900*mib, 0)
	a.purgeErr = errors.New("no")
	h.run(14, true)
	if s := h.state("a"); s.Phase != "Backoff" {
		t.Fatalf("a: %+v", s)
	}
	for _, tr := range h.r.trackers {
		if tr.pod.Name == "a" {
			called := false
			tr.tick(h.ctx, nil, func() bool { called = true; return true })
			if called {
				t.Error("a pod in backoff asked for a slot")
			}
		}
	}
}

func TestAPurgeIsAskedForAgainWithTheSameID(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	a.set(func() { a.purgeErr, a.purgeErrOnce = status.Error(codes.Unavailable, "connection reset"), true })
	h.run(14, true)
	h.wantPatches(shrunk)
	if len(a.purges) != 2 || a.purges[0] != a.purges[1] {
		t.Errorf("purges %v", a.purges)
	}
}

func TestARejectedGrowthIsReported(t *testing.T) {
	h, a := one(t, nil)
	h.run(14, true)
	h.watching(a)
	h.refusing("a")
	drain(h)
	a.burst(230 * mib)
	h.eventually("a refusal", func() bool {
		h.reconcile()
		return h.state("a").Reason == "GrowthRejected"
	})
	if v := gaugeOf(t, "reclaim_growth_blocked", "a"); v != 1 {
		t.Errorf("blocked = %v", v)
	}
	if !meta.IsStatusConditionTrue(h.policy("p").Status.Conditions, "GrowthBlocked") {
		t.Error("no condition says so")
	}
	h.allowAll()
	h.eventually("growth", func() bool { a.burst(230 * mib); return len(h.seen()) == 2 })
	h.kubelet()
	h.reconcile()
	if v := gaugeOf(t, "reclaim_growth_blocked", "a"); v != 0 {
		t.Errorf("blocked = %v after it worked", v)
	}
}

func TestAnOldVerdictIsNotAboutTheNewSize(t *testing.T) {
	t.Parallel()
	pod := testPod("a", "", "512Mi", "1Gi")
	pod.Generation = 5
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodResizePending, Status: "True", Reason: corev1.PodReasonInfeasible, ObservedGeneration: 4}}
	if _, infeasible, problem := resizeState(pod, &pod.Spec.Containers[0]); infeasible || problem != "" {
		t.Errorf("believed it: %v %q", infeasible, problem)
	}
	pod.Status.Conditions[0].ObservedGeneration = 5
	if _, infeasible, _ := resizeState(pod, &pod.Spec.Containers[0]); !infeasible {
		t.Error("ignored a current one")
	}
}

func object(name string, spec map[string]any) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": name}, "spec": spec}}
}

func TestOtherAutoscalers(t *testing.T) {
	t.Parallel()
	target := map[string]any{"kind": "Deployment", "name": "web"}
	containers := func(p ...any) map[string]any { return map[string]any{"containerPolicies": p} }
	metric := func(kind, field string, m map[string]any) map[string]any {
		return map[string]any{"scaleTargetRef": target, "metrics": []any{map[string]any{"type": kind, field: m}}}
	}
	memory := func(kind string) map[string]any {
		return map[string]any{"name": "memory", "target": map[string]any{"type": kind}}
	}
	other := memory("Utilization")
	other["container"] = "sidecar"
	for name, c := range map[string]struct {
		vpa, hpa map[string]any
		want     string
	}{
		"VPA":                       {vpa: map[string]any{"targetRef": target}, want: "ManagedByVPA"},
		"VPA that only recommends":  {vpa: map[string]any{"targetRef": target, "updatePolicy": map[string]any{"updateMode": "Off"}}},
		"VPA for CPU":               {vpa: map[string]any{"targetRef": target, "resourcePolicy": containers(map[string]any{"containerName": "*", "controlledResources": []any{"cpu"}})}},
		"VPA for other containers":  {vpa: map[string]any{"targetRef": target, "resourcePolicy": containers(map[string]any{"containerName": "app", "mode": "Off"}, map[string]any{"containerName": "*"})}},
		"VPA for another workload":  {vpa: map[string]any{"targetRef": map[string]any{"kind": "StatefulSet", "name": "web"}}},
		"HPA on memory utilization": {hpa: metric("Resource", "resource", memory("Utilization")), want: "ConflictingHPA"},
		"HPA on memory in bytes":    {hpa: metric("Resource", "resource", memory("AverageValue"))},
		"HPA on CPU":                {hpa: metric("Resource", "resource", map[string]any{"name": "cpu", "target": map[string]any{"type": "Utilization"}})},
		"HPA on another container":  {hpa: metric("ContainerResource", "containerResource", other)},
	} {
		yes := true
		pod := testPod("a", "1.1.1.1", "1Gi", "1Gi")
		pod.Labels["pod-template-hash"] = "5d9c"
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-5d9c", Controller: &yes}}
		h := newHarness(t, testPolicy(nil), pod)
		h.agent("1.1.1.1", 200*mib, 700*mib)
		h.rivals = map[string][]unstructured.Unstructured{}
		if c.vpa != nil {
			h.rivals[vpaList.Kind] = []unstructured.Unstructured{object("v", c.vpa)}
		}
		if c.hpa != nil {
			h.rivals[hpaList.Kind] = []unstructured.Unstructured{object("h", c.hpa)}
		}
		h.reconcile()
		s := h.state("a")
		if refused := s.Phase == "Refused"; refused != (c.want != "") || refused && s.Reason != c.want {
			t.Errorf("%s: %s %s", name, s.Phase, s.Reason)
		}
	}
}

func TestTheWaitAfterAMissSurvivesARestart(t *testing.T) {
	t.Parallel()
	h, _ := one(t, func(s *reclaimv1.ReclaimPolicySpec) {
		s.Guard = &reclaimv1.Guard{Query: "p99", Max: resource.MustParse("50m")}
	})
	latency := 0.3
	query := func(context.Context, string) (float64, error) { return latency, nil }
	h.r.Query = query
	h.run(20, true)
	if g := h.policy("p").Status.Guard; g == nil || g.State != "Open" || g.Until == nil || g.HoldSeconds != 300 {
		t.Fatalf("guard %+v", g)
	}
	latency = 0.01
	h.startOperator()
	h.r.Query = query
	n := len(h.seen())
	h.run(120, true)
	if len(h.seen()) != n {
		t.Error("the new operator shrank during the wait")
	}
}

func TestOnlySoManyPodsPerPolicy(t *testing.T) {
	t.Parallel()
	objs := []client.Object{}
	for i := range maxPods + 5 {
		objs = append(objs, testPod(fmt.Sprintf("p%04d", i), "", "1Gi", "1Gi"))
	}
	h := newHarness(t, objs...)
	p := testPolicy(nil)
	p.Status.Pods = []reclaimv1.PodState{{Name: "p1004", UID: "uid-p1004"}}
	pods, total, err := h.r.runningPods(h.ctx, p)
	if err != nil || len(pods) != maxPods || total != maxPods+5 {
		t.Fatalf("%d of %d, %v", len(pods), total, err)
	}
	if pods[0].Name != "p1004" {
		t.Error("a pod that was already managed is not the first to be kept")
	}
}

func TestEvictionsAreCounted(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(3, true)
	pod := h.pod("a")
	pod.Status.Phase, pod.Status.Reason, pod.Status.Message = corev1.PodFailed, "Evicted", "The node was low on resource: memory. Threshold quantity: 100Mi, available: 90Mi. "
	if err := h.c.Status().Update(h.ctx, pod); err != nil {
		t.Fatal(err)
	}
	drain(h)
	count := func() (n float64) {
		families, err := metrics.Registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range families {
			for _, m := range f.GetMetric() {
				if f.GetName() == "reclaim_evictions_total" && strings.Contains(m.String(), `"memory"`) {
					n += m.GetCounter().GetValue()
				}
			}
		}
		return n
	}
	memory := count()
	h.reconcile()
	h.reconcile()
	if got := strings.Count(drain(h), "ManagedPodEvicted"); got != 1 {
		t.Errorf("reported %d times", got)
	}
	if count() < memory+1 { // Other tests may count too.
		t.Error("not counted as an eviction for lack of memory")
	}
}

// A slow admission webhook must not hold up the other policies.
func TestASlowPatchBlocksNoOtherPolicy(t *testing.T) {
	t.Parallel()
	other := testPolicy(nil)
	other.Name, other.Spec.Selector.MatchLabels = "q", map[string]string{"app": "y"}
	pod := testPod("b", "1.1.1.2", "1Gi", "1Gi")
	pod.Labels["app"] = "y"
	h := newHarness(t, testPolicy(nil), other, testPod("a", "1.1.1.1", "1Gi", "1Gi"), pod)
	a := h.agent("1.1.1.1", 200*mib, 700*mib)
	h.agent("1.1.1.2", 200*mib, 700*mib)
	h.run(14, true)
	h.watching(a)
	entered, release := make(chan struct{}, 10), make(chan struct{})
	h.mu.Lock()
	h.refuse = func(string) error { entered <- struct{}{}; <-release; return nil }
	h.mu.Unlock()
	a.burst(230 * mib)
	<-entered
	go func() {
		_, _ = h.r.Reconcile(h.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "p"}})
	}()
	time.Sleep(50 * time.Millisecond) // That one now waits for the pod.
	done := make(chan struct{})
	go func() {
		_, _ = h.r.Reconcile(h.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "q"}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the other policy was held up")
	}
	close(release)
}

func TestPausingTheOperatorStopsShrinks(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.r.Paused = true
	h.run(20, true)
	h.wantPatches()
	if s := h.state("a"); s.Reason != "Paused" {
		t.Errorf("state %+v", s)
	}
}

func TestABrokenAgentCannotFloodTheHistory(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(3, true)
	h.eventually("a watch", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return len(a.watchers) > 0 })
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.watchers {
		ch <- agent.Event{Current: 300 * mib, Heap: &policy.Usage{Current: 300 * mib}}
		ch <- agent.Event{Current: 900 * mib, Heap: &policy.Usage{Current: 900 * mib}} // At the same moment.
		ch <- agent.Event{}                                                            // Unreadable files.
	}
	time.Sleep(20 * time.Millisecond)
	for _, tr := range h.r.trackers {
		tr.mu.Lock()
		if tr.stats.Current != 300*mib || tr.usage != 900*mib {
			t.Errorf("stats %d, usage %d MiB", tr.stats.Current/mib, tr.usage/mib)
		}
		tr.mu.Unlock()
	}
}
