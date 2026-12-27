package controller

import (
	"errors"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

func testNode(name, allocatable string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{"memory": resource.MustParse(allocatable)}}}
}

func podOn(node, name, ip string) *corev1.Pod {
	p := testPod(name, ip, "1Gi", "1Gi")
	p.Spec.NodeName = node
	return p
}

// freed is what all pods on a node request less than their original 1 GiB.
func (h *harness) freed(node string) int64 {
	h.Helper()
	var pods corev1.PodList
	if err := h.c.List(h.ctx, &pods); err != nil {
		h.Fatal(err)
	}
	var sum int64
	for _, p := range pods.Items {
		if p.Spec.NodeName == node {
			req, _ := memoryOf(p.Spec.Containers[0].Resources)
			sum += 1024*mib - req
		}
	}
	return sum
}

func manyShrinks(s *reclaimv1.ReclaimPolicySpec) { s.MaxConcurrentShrinks = 10 }

func TestSavingsStayWithinTheNodesLimit(t *testing.T) {
	t.Parallel()
	objs := []client.Object{testPolicy(manyShrinks), testNode("n1", "4Gi"), testNode("n2", "4Gi"), podOn("n2", "z", "1.1.2.1")}
	for i := range 4 {
		objs = append(objs, podOn("n1", fmt.Sprintf("p%d", i), fmt.Sprintf("1.1.1.%d", i)))
	}
	h := newHarness(t, objs...)
	h.r.MaxNodeSavingsPercent = 25 // 1 GiB. One pod can free about 750 MiB.
	for i := range 4 {
		h.agent(fmt.Sprintf("1.1.1.%d", i), 200*mib, 700*mib)
	}
	h.agent("1.1.2.1", 200*mib, 700*mib)
	for range 60 { // Also at every moment in between, not only at the end.
		h.run(1, true)
		if got := h.freed("n1"); got > 1024*mib {
			t.Fatalf("%d MiB freed on n1, limit is 1024", got/mib)
		}
	}
	if got := h.freed("n1"); got < 900*mib {
		t.Errorf("only %d MiB freed on n1: the limit should be used", got/mib)
	}
	if got := h.freed("n2"); got < 700*mib {
		t.Errorf("only %d MiB freed on n2, which has room", got/mib)
	}
	held := 0
	for i := range 4 {
		if h.state(fmt.Sprintf("p%d", i)).Reason == "NodeSavingsLimit" {
			held++
		}
	}
	if held < 2 {
		t.Errorf("%d pods say that the node's limit holds them, want at least 2", held)
	}
}

func TestGrowthGivesItsShareToAnotherPod(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testPolicy(manyShrinks), testNode("n1", "4Gi"), podOn("n1", "a", "1.1.1.1"), podOn("n1", "b", "1.1.1.2"))
	h.r.MaxNodeSavingsPercent = 20 // 819 MiB
	a := h.agent("1.1.1.1", 200*mib, 700*mib)
	h.agent("1.1.1.2", 950*mib, 0)
	h.run(14, true)
	h.wantPatches(shrunk)
	h.agents["1.1.1.2:9443"].set(func() { h.agents["1.1.1.2:9443"].live = 200 * mib })
	h.run(30, true)
	h.wantPatches(shrunk) // b has to wait.
	h.watching(a)
	a.burst(900 * mib)
	h.eventually("a growth", func() bool { return len(h.seen()) == 2 })
	h.run(10, true)
	if got := h.seen(); len(got) < 3 || got[2][0] != 'b' {
		t.Fatalf("patches = %v, want b to shrink once a has grown", got)
	}
}

func TestANewOperatorRemembersOtherPoliciesSavings(t *testing.T) {
	t.Parallel()
	other := testPolicy(nil)
	other.Name = "q"
	other.Spec.Selector.MatchLabels = map[string]string{"app": "y"}
	b := podOn("n1", "b", "1.1.1.2")
	b.Labels["app"] = "y"
	h := newHarness(t, testPolicy(nil), other, testNode("n1", "4Gi"), podOn("n1", "a", "1.1.1.1"), b)
	h.r.MaxNodeSavingsPercent = 20
	h.agent("1.1.1.1", 200*mib, 700*mib)
	h.agent("1.1.1.2", 200*mib, 700*mib)
	h.run(14, true)
	h.wantPatches(shrunk)

	h.startOperator()
	h.r.MaxNodeSavingsPercent = 20
	for range 40 { // Only q is reconciled, as if p's turn had not come yet.
		if _, err := h.r.Reconcile(h.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "q"}}); err != nil {
			t.Fatal(err)
		}
		h.kubelet()
		h.advance(1e9)
	}
	h.wantPatches(shrunk)
}

func TestAnUnknownNodeStopsShrinks(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testPolicy(nil), podOn("gone", "a", "1.1.1.1"))
	h.r.MaxNodeSavingsPercent = 50
	h.agent("1.1.1.1", 200*mib, 700*mib)
	h.run(30, true)
	h.wantPatches()
}

func TestARejectedShrinkReturnsItsShare(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testPolicy(nil), testNode("n1", "4Gi"), podOn("n1", "a", "1.1.1.1"))
	h.r.MaxNodeSavingsPercent = 50
	h.agent("1.1.1.1", 200*mib, 700*mib)
	h.patchErr = errors.New("no")
	h.run(14, true)
	if n := len(h.r.savings.pods); n != 0 {
		t.Fatalf("%d pods hold a share, want none", n)
	}
}

func TestADeletedPolicyReturnsItsShare(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testPolicy(nil), testNode("n1", "4Gi"), podOn("n1", "a", "1.1.1.1"))
	h.agent("1.1.1.1", 200*mib, 700*mib)
	h.r.MaxNodeSavingsPercent = 50
	h.run(14, true)
	if n := len(h.r.savings.pods); n != 1 {
		t.Fatalf("%d pods hold a share, want 1", n)
	}
	if err := h.c.Delete(h.ctx, testPolicy(nil)); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if n := len(h.r.savings.pods); n != 0 {
		t.Fatalf("%d pods hold a share after deletion, want none", n)
	}
}
