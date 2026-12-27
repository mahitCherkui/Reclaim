package controller

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

// 200 MiB live needs 200*1.05/0.8 = 262.5 MiB to stay clear of its own watermark.
const shrunk = "a 263 1024"

func one(t *testing.T, change func(*reclaimv1.ReclaimPolicySpec)) (*harness, *fakeAgent) {
	h := newHarness(t, testPolicy(change), testPod("a", "1.1.1.1", "1Gi", "1Gi"))
	return h, h.agent("1.1.1.1", 200*mib, 700*mib)
}

func (h *harness) wantPatches(want ...string) {
	h.Helper()
	if got := h.seen(); !reflect.DeepEqual(got, want) && len(got)+len(want) > 0 {
		h.Fatalf("patches = %v, want %v", got, want)
	}
}

func TestObserveReportsAndChangesNothing(t *testing.T) {
	t.Parallel()
	h, a := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.Mode = reclaimv1.ModeObserve })
	h.run(30, true)
	h.wantPatches()
	if len(a.purges) != 0 {
		t.Error("purged in Observe mode")
	}
	if s := h.state("a"); s.Phase != "Observing" || s.Target.Value() != 263*mib {
		t.Errorf("state = %+v", s)
	}
}

func TestObserveKeepsManualChanges(t *testing.T) {
	t.Parallel()
	h, _ := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.Mode = reclaimv1.ModeObserve })
	h.run(3, true)
	var pod corev1.Pod
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "a"}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Spec.Containers[0].Resources.Requests["memory"] = resource.MustParse("512Mi")
	pod.Generation++
	if err := h.c.Update(h.ctx, &pod); err != nil {
		t.Fatal(err)
	}
	h.run(15, true)
	h.wantPatches()
}

func TestShrinkCycle(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(9, true)
	h.wantPatches() // The window is not full yet.
	h.run(5, true)
	h.wantPatches(shrunk)
	if len(a.purges) != 1 {
		t.Errorf("purges = %v", a.purges)
	}
	if s := h.state("a"); s.Phase != "Cooldown" || s.Reason != "Shrunk" || s.OriginalRequest.Value() != 1024*mib {
		t.Errorf("state = %+v", s)
	}
	h.run(60, true)
	h.wantPatches(shrunk) // Nothing more to gain, so nothing more happens.
}

func TestFollowMovesTheLimitToo(t *testing.T) {
	t.Parallel()
	h, _ := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = reclaimv1.LimitFollow })
	h.run(15, true)
	h.wantPatches("a 263 263")
}

func (h *harness) setLimitPolicy(l reclaimv1.LimitPolicy) {
	h.Helper()
	var p reclaimv1.ReclaimPolicy
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, &p); err != nil {
		h.Fatal(err)
	}
	p.Spec.LimitPolicy = l
	if err := h.c.Update(h.ctx, &p); err != nil {
		h.Fatal(err)
	}
}

func TestSwitchingLimitPolicyMovesTheLimit(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.setLimitPolicy(reclaimv1.LimitFollow)
	h.run(40, true)
	h.wantPatches(shrunk, "a 263 263")
	h.setLimitPolicy(reclaimv1.LimitFixed)
	h.run(3, true)
	h.wantPatches(shrunk, "a 263 263", shrunk)
}

func TestSwitchingToFollowNeverLowersTheLimitUnderPressure(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk)
	h.setLimitPolicy(reclaimv1.LimitFollow)
	h.reconcile()
	// The limit is still at the maximum, so there is nothing to grow and no watermark.
	h.eventually("a watch without a watermark", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, mark := range a.watchers {
			if mark == 0 {
				return true
			}
		}
		return false
	})
	a.burst(230 * mib)
	h.run(3, true)
	h.wantPatches(shrunk)
}

func TestOriginalSizeIsSavedBeforeTheFirstPatch(t *testing.T) {
	t.Parallel()
	h, _ := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.Window.Duration = 0 })
	h.reconcile()
	h.wantPatches()
	if s := h.state("a"); s.OriginalRequest.Value() != 1024*mib {
		t.Fatalf("state = %+v", s)
	}
	h.reconcile()
	h.wantPatches(shrunk)
}

func TestPressureGrowsAtOnce(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk)
	h.watching(a)
	a.burst(230 * mib) // No reconcile is needed.
	h.eventually("growth", func() bool { return len(h.seen()) == 2 })
	h.wantPatches(shrunk, "a 316 1024") // 1.2 x 263
	h.kubelet()
	h.reconcile()
	if s := h.state("a"); s.Reason != "Grown" {
		t.Errorf("state = %+v", s)
	}
	h.run(15, true)
	h.wantPatches(shrunk, "a 316 1024") // Cooldown after growth, or the pod is cut mid-burst.
}

func TestReturningBurstGetsItsEarlierSizeAtOnce(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	a.burst(600 * mib)
	h.run(3, true)
	a.burst(200 * mib)
	h.run(40, true)
	h.wantPatches("a 788 1024", shrunk) // The first shrink still has the burst in its window.
	h.watching(a)
	a.burst(230 * mib) // The start of the same burst.
	h.eventually("growth", func() bool { return len(h.seen()) == 3 })
	h.wantPatches("a 788 1024", shrunk, "a 788 1024") // 600 x 1.05 / 0.8
}

func TestFollowOvershootsBecauseItsLimitMoves(t *testing.T) {
	t.Parallel()
	h, a := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = reclaimv1.LimitFollow })
	h.run(14, true)
	h.wantPatches("a 263 263")
	h.watching(a)
	a.burst(230 * mib)
	h.eventually("growth", func() bool { return len(h.seen()) == 2 })
	if got := h.seen()[1]; got == "a 316 316" {
		t.Errorf("patch = %q: too little room for a burst that is still climbing", got)
	}
}

func TestFollowIsWatchedMoreClosely(t *testing.T) {
	t.Parallel()
	for limit, want := range map[reclaimv1.LimitPolicy]time.Duration{reclaimv1.LimitFixed: 250 * time.Millisecond, reclaimv1.LimitFollow: 50 * time.Millisecond} {
		h, a := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = limit })
		h.run(3, true)
		h.eventually("a watch", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.interval == want })
	}
}

func TestPushedStatisticsReplaceReadingsUntilTheyStop(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(3, true)
	h.eventually("a watch", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return len(a.watchers) > 0 })
	a.set(func() { a.dirty, a.reads = 77*mib, 0 })
	a.beat()
	h.eventually("the pushed statistics", func() bool {
		for _, tr := range h.r.trackers {
			tr.mu.Lock()
			defer tr.mu.Unlock()
			return tr.stats.Reclaimable == 77*mib
		}
		return false
	})
	reads := func() int { a.mu.Lock(); defer a.mu.Unlock(); return a.reads }
	h.advance(1500 * time.Millisecond) // Longer than a reading of our own would last.
	h.reconcile()
	if n := reads(); n != 0 {
		t.Errorf("%d readings although the agent sends them by itself", n)
	}
	h.advance(time.Second)
	h.reconcile()
	if reads() == 0 {
		t.Error("no reading although the agent has fallen silent")
	}
}

func TestSecondGrowthIsNotAFailure(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.watching(a)
	a.burst(230 * mib)
	h.eventually("growth", func() bool { return len(h.seen()) == 2 })
	drain(h)
	h.eventually("a second growth before the first is applied", func() bool {
		a.burst(390 * mib)
		return len(h.seen()) >= 3
	})
	if got := drain(h); strings.Contains(got, "GrowthBlocked") {
		t.Errorf("events: %s", got)
	}
}

func TestGrowthIsRetriedAfterAnAPIFailure(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.watching(a)
	h.mu.Lock()
	h.patchErr = errors.New("API down")
	h.mu.Unlock()
	a.burst(230 * mib)
	h.eventually("a failed growth", func() bool { return strings.Contains(drain(h), "GrowthBlocked") })
	h.mu.Lock()
	h.patchErr = nil
	h.mu.Unlock()
	h.eventually("growth", func() bool {
		a.burst(230 * mib)
		return len(h.seen()) == 2
	})
}

func drain(h *harness) string {
	var out strings.Builder
	for {
		select {
		case e := <-h.recorder.Events:
			out.WriteString(e + "\n")
		default:
			return out.String()
		}
	}
}

func TestFailedPurgeChangesNothing(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	a.purgeErr = errors.New("no")
	h.run(14, true)
	h.wantPatches()
	if s := h.state("a"); s.Phase != "Backoff" || s.Reason != "PurgeFailed" {
		t.Errorf("state = %+v", s)
	}
	a.set(func() { a.purgeErr = nil })
	h.run(12, true)
	h.wantPatches(shrunk)
	if a.purges[0] == a.purges[1] {
		t.Error("a new attempt must use a new request ID, or the agent replays the old result")
	}
}

func TestStuckResizeIsUndone(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(12, false)
	h.wantPatches(shrunk)
	h.run(16, false)
	h.wantPatches(shrunk, "a 1024 1024")
	if s := h.state("a"); s.Phase != "Backoff" || s.Reason != "ResizeTimeout" {
		t.Errorf("state = %+v", s)
	}
}

func TestOperatorRestartMidResize(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(12, false)
	h.wantPatches(shrunk)
	h.startOperator()
	h.reconcile()
	if s := h.state("a"); s.Phase != "Resizing" {
		t.Fatalf("state = %+v", s)
	}
	h.kubelet()
	h.run(2, true)
	h.wantPatches(shrunk)
	if s := h.state("a"); s.Reason != "Shrunk" || s.OriginalRequest.Value() != 1024*mib {
		t.Errorf("state = %+v", s)
	}
}

func TestLostAgentGetsMemoryBack(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk)
	a.set(func() { a.down = true })
	h.run(25, true)
	h.wantPatches(shrunk) // Brief outages are tolerated.
	h.run(10, true)
	h.wantPatches(shrunk, "a 1024 1024")
	h.run(60, true)
	h.wantPatches(shrunk, "a 1024 1024") // And no shrink while blind.
}

func TestDeletingThePolicyRestoresPods(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	p := testPolicy(nil)
	if err := h.c.Delete(h.ctx, p); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.wantPatches(shrunk, "a 1024 1024")
	if err := h.c.Get(h.ctx, client.ObjectKeyFromObject(p), p); err != nil {
		t.Fatal("the policy went before the node had applied the original size")
	}
	h.kubelet()
	h.reconcile()
	if err := h.c.Get(h.ctx, client.ObjectKeyFromObject(p), p); err == nil {
		t.Error("the policy should be gone")
	}
}

func TestSwitchingToObserveRestoresPods(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	var p reclaimv1.ReclaimPolicy
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, &p); err != nil {
		t.Fatal(err)
	}
	p.Spec.Mode = reclaimv1.ModeObserve
	if err := h.c.Update(h.ctx, &p); err != nil {
		t.Fatal(err)
	}
	h.run(20, true)
	h.wantPatches(shrunk, "a 1024 1024")
}

func TestNarrowingTheSelectorRestoresPodsLeftBehind(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk)
	var p reclaimv1.ReclaimPolicy
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, &p); err != nil {
		t.Fatal(err)
	}
	p.Spec.Selector.MatchLabels = map[string]string{"app": "other"}
	if err := h.c.Update(h.ctx, &p); err != nil {
		t.Fatal(err)
	}
	h.run(3, true)
	h.wantPatches(shrunk, "a 1024 1024")
}

func TestPodTakenOverIsRestoredOnce(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.wantPatches(shrunk)
	older := testPolicy(nil)
	older.Name, older.CreationTimestamp = "older", metav1.Unix(1, 0)
	if err := h.c.Create(h.ctx, older); err != nil {
		t.Fatal(err)
	}
	h.run(3, true)
	h.wantPatches(shrunk, "a 1024 1024")
	if s := h.state("a"); s.Phase != "Refused" || s.OriginalRequest != nil {
		t.Errorf("state %+v", s)
	}
	// The new owner may now choose any size.
	var pod corev1.Pod
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "a"}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = *bytesQuantity(500 * mib)
	if err := h.c.Update(h.ctx, &pod); err != nil {
		t.Fatal(err)
	}
	h.run(5, true)
	h.wantPatches(shrunk, "a 1024 1024")
}

func TestOOMKilledContainerGetsMemoryBack(t *testing.T) {
	t.Parallel()
	for name, term := range map[string]corev1.ContainerStateTerminated{
		"reported":   {Reason: "OOMKilled", ExitCode: 137},
		"unreported": {Reason: "Error", ExitCode: 137},
	} {
		t.Run(name, func(t *testing.T) { testKilled(t, term, "a 263 263", "a 1024 1024") })
	}
	t.Run("crash", func(t *testing.T) {
		testKilled(t, corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 139}, "a 263 263")
	})
}

func testKilled(t *testing.T, term corev1.ContainerStateTerminated, want ...string) {
	h, _ := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = reclaimv1.LimitFollow })
	h.run(14, true)
	var pod corev1.Pod
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "a"}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.ContainerStatuses[0].RestartCount = 1
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated = &term
	if err := h.c.Status().Update(h.ctx, &pod); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.wantPatches(want...)
}

func TestShrinksAreStaggered(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testPolicy(nil), testPod("a", "1.1.1.1", "1Gi", "1Gi"), testPod("b", "1.1.1.2", "1Gi", "1Gi"), testPod("c", "1.1.1.3", "1Gi", "1Gi"))
	for _, ip := range []string{"1.1.1.1", "1.1.1.2", "1.1.1.3"} {
		h.agent(ip, 200*mib, 700*mib)
	}
	h.run(12, false)
	if got := len(h.seen()); got != 1 {
		t.Fatalf("%d pods shrank at once, want 1", got)
	}
	h.run(8, true)
	if got := len(h.seen()); got != 3 {
		t.Fatalf("%d pods shrank in total, want 3", got)
	}
}

func TestOlderPolicyWins(t *testing.T) {
	t.Parallel()
	older := testPolicy(nil)
	older.Name, older.CreationTimestamp = "older", metav1.Unix(1, 0)
	h := newHarness(t, testPolicy(nil), older, testPod("a", "1.1.1.1", "1Gi", "1Gi"))
	h.agent("1.1.1.1", 200*mib, 700*mib)
	h.run(15, true)
	h.wantPatches()
	if s := h.state("a"); s.Reason != "ConflictingPolicy" {
		t.Errorf("state = %+v", s)
	}
}

func TestUnsupportedPods(t *testing.T) {
	t.Parallel()
	follow := func(s *reclaimv1.ReclaimPolicySpec) { s.LimitPolicy = reclaimv1.LimitFollow }
	guaranteed := func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits["cpu"] = p.Spec.Containers[0].Resources.Requests["cpu"]
	}
	for name, c := range map[string]struct {
		pod    func(*corev1.Pod)
		policy func(*reclaimv1.ReclaimPolicySpec)
		want   string
	}{
		"burstable is fine":      {nil, nil, ""},
		"guaranteed with Follow": {guaranteed, follow, ""},
		"guaranteed with Fixed":  {guaranteed, nil, "QoSWouldChange"},
		"wrong container":        {nil, func(s *reclaimv1.ReclaimPolicySpec) { s.ContainerName = "z" }, "ContainerNotFound"},
		"no request": {func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: corev1.ResourceList{"cpu": resource.MustParse("1")}}
		}, nil, "NoMemoryRequest"},
		"restart needed": {func(p *corev1.Pod) {
			p.Spec.Containers[0].ResizePolicy = []corev1.ContainerResizePolicy{{ResourceName: "memory", RestartPolicy: corev1.RestartContainer}}
		}, nil, "RestartRequired"},
		"no limit with Follow": {func(p *corev1.Pod) { delete(p.Spec.Containers[0].Resources.Limits, "memory") }, follow, "NoMemoryLimit"},
		"no limit with Fixed":  {func(p *corev1.Pod) { delete(p.Spec.Containers[0].Resources.Limits, "memory") }, nil, ""},
		"pod-level resources":  {func(p *corev1.Pod) { p.Spec.Resources = &corev1.ResourceRequirements{} }, nil, "PodLevelResources"},
	} {
		pod := testPod("a", "", "512Mi", "1Gi")
		if name == "guaranteed with Follow" || name == "guaranteed with Fixed" {
			pod = testPod("a", "", "1Gi", "1Gi")
		}
		if c.pod != nil {
			c.pod(pod)
		}
		if got, _ := unsupported(pod, &testPolicy(c.policy).Spec, &reclaimv1.PodState{}); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestResizeState(t *testing.T) {
	t.Parallel()
	pod := testPod("a", "", "512Mi", "1Gi")
	check := func(what string, applied, infeasible bool, problem string) {
		t.Helper()
		a, i, p := resizeState(pod, &pod.Spec.Containers[0])
		if a != applied || i != infeasible || p != problem {
			t.Errorf("%s: %v %v %q", what, a, i, p)
		}
	}
	check("settled", true, false, "")
	pod.Spec.Containers[0].Resources.Requests["memory"] = resource.MustParse("256Mi")
	check("patched", false, false, "")
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodResizeInProgress, Status: "True", Reason: corev1.PodReasonError}}
	check("stuck", false, false, "ResizeError")
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodResizePending, Status: "True", Reason: corev1.PodReasonInfeasible}}
	check("infeasible", false, true, "ResizeInfeasible")
}

func TestOwnerName(t *testing.T) {
	t.Parallel()
	yes := true
	pod := testPod("web-5d9c-x", "", "1Gi", "1Gi")
	pod.Labels["pod-template-hash"] = "5d9c"
	pod.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-5d9c", Controller: &yes}}
	if kind, name := owner(pod); kind != "Deployment" || name != "web" {
		t.Errorf("got %s %q", kind, name)
	}
}

// Many pods with bursts and reconciles at the same time, for the race detector.
func TestConcurrentGrowthAndReconcile(t *testing.T) {
	t.Parallel()
	h, a := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.Window.Duration, s.Cooldown.Duration = 0, 0 })
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			a.burst(int64(150+i%300) * mib)
			a.set(func() { a.dirty = 100 * mib })
			time.Sleep(time.Millisecond)
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
			h.reconcile()
			h.kubelet()
			h.advance(time.Second)
		}
	}
}

// purgesAfter lets a pod shrink, takes the memory back with a burst, and counts purges once the
// normal cooldown is long over.
func purgesAfter(t *testing.T, h *harness, a *fakeAgent, seconds int) int {
	t.Helper()
	h.run(14, true)
	h.wantPatches(shrunk)
	h.watching(a)
	a.burst(900 * mib)
	h.eventually("a growth", func() bool { return len(h.seen()) == 2 })
	a.set(func() { a.live, a.dirty = 200*mib, 700*mib })
	h.run(seconds, true)
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.purges)
}

func TestTheCPUBudgetSpacesShrinks(t *testing.T) {
	t.Parallel()
	// 6 s of CPU at 2% of one core pays for itself in 300 s.
	h, a := one(t, func(s *reclaimv1.ReclaimPolicySpec) { s.CPUBudgetPercent = 2 })
	a.cost = 6 * time.Second
	if n := purgesAfter(t, h, a, 200); n != 1 {
		t.Fatalf("%d purges within the budget's wait, want 1", n)
	}
	h.startOperator() // The wait must survive a restart and the growth.
	h.run(60, true)
	if n := len(a.purges); n != 1 {
		t.Fatalf("%d purges after a restart, want 1", n)
	}
	h.run(60, true)
	if n := len(a.purges); n != 2 {
		t.Fatalf("%d purges once the wait was over, want 2", n)
	}
}

func TestWithoutABudgetTheCooldownDecides(t *testing.T) {
	t.Parallel()
	h, a := one(t, nil)
	a.cost = 6 * time.Second
	if n := purgesAfter(t, h, a, 200); n != 2 {
		t.Fatalf("%d purges, want 2", n)
	}
}

func TestPausedPodsGrowButDoNotShrink(t *testing.T) {
	annotated := testPod("a", "1.1.1.1", "512Mi", "1Gi")
	annotated.Annotations = map[string]string{"reclaim.dev/paused": "true", "other": "x"}
	if _, err := TrimPod(annotated); err != nil { // as the cache does
		t.Fatal(err)
	}
	for name, objs := range map[string][]client.Object{
		"by policy":     {testPolicy(func(s *reclaimv1.ReclaimPolicySpec) { s.Paused = true }), testPod("a", "1.1.1.1", "512Mi", "1Gi")},
		"by annotation": {testPolicy(nil), annotated},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, objs...)
			a := h.agent("1.1.1.1", 200*mib, 100*mib)
			h.run(30, true)
			h.wantPatches()
			if s := h.state("a"); s.Phase != "Stable" || s.Reason != "Paused" {
				t.Errorf("state = %+v", s)
			}
			h.watching(a)
			a.burst(500 * mib)
			h.eventually("a growth", func() bool { return len(h.seen()) == 1 })
		})
	}
}

// gaugeOf reads one pod's gauge the way Prometheus would.
func gaugeOf(t *testing.T, name, pod string) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["pod"] == pod && labels["policy"] == "p" {
				return m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("no %s for pod %s", name, pod)
	return 0
}

func TestBlockedGrowthShowsInTheMetrics(t *testing.T) {
	h, a := one(t, nil)
	h.run(14, true)
	h.watching(a)
	a.burst(230 * mib)
	h.eventually("growth", func() bool { return len(h.seen()) == 2 })
	h.reconcile()
	if v := gaugeOf(t, "reclaim_growth_blocked", "a"); v != 0 {
		t.Errorf("blocked = %v right after the patch", v)
	}
	var pod corev1.Pod
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "a"}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodResizePending, Status: "True", Reason: corev1.PodReasonDeferred}}
	if err := h.c.Status().Update(h.ctx, &pod); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if v := gaugeOf(t, "reclaim_growth_blocked", "a"); v != 1 {
		t.Errorf("blocked = %v while the node has no room", v)
	}
	h.kubelet()
	h.reconcile()
	if v := gaugeOf(t, "reclaim_growth_blocked", "a"); v != 0 {
		t.Errorf("blocked = %v after the growth was applied", v)
	}
}
