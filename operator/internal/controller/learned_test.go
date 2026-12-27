package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

func learnedStrategy(s *reclaimv1.ReclaimPolicySpec) {
	s.Strategy = reclaimv1.StrategyLearned
	s.Cooldown.Duration, s.Window.Duration = 5*time.Second, 40*time.Second
}

// cycle is one burst of 5 s and a quiet period of 95 s.
func (h *harness) cycle(a *fakeAgent, quiet int) {
	h.watching(a)
	a.burst(700 * mib)
	h.run(5, true)
	a.set(func() { a.live, a.dirty = 200*mib, 500*mib })
	h.run(quiet, true)
}

func TestLearnedShrinksSoonerOnceItKnowsTheRhythm(t *testing.T) {
	t.Parallel()
	waits := map[reclaimv1.Strategy]int{}
	for _, strategy := range []reclaimv1.Strategy{reclaimv1.StrategyReactive, reclaimv1.StrategyLearned} {
		h, a := one(t, func(s *reclaimv1.ReclaimPolicySpec) { learnedStrategy(s); s.Strategy = strategy })
		h.run(42, true)
		for range 6 {
			h.cycle(a, 95)
		}
		h.watching(a)
		a.burst(700 * mib)
		h.run(5, true)
		a.set(func() { a.live, a.dirty = 200*mib, 500*mib })
		n := len(h.seen())
		for len(h.seen()) == n && waits[strategy] < 100 {
			h.run(1, true)
			waits[strategy]++
		}
	}
	if r, l := waits[reclaimv1.StrategyReactive], waits[reclaimv1.StrategyLearned]; r < 35 || l > 12 {
		t.Errorf("shrank %d s after a burst with Reactive and %d s with Learned", r, l)
	}
}

func TestLearnedGrowsBeforeARegularBurst(t *testing.T) {
	t.Parallel()
	h, a := one(t, learnedStrategy)
	h.run(42, true)
	for range 7 {
		h.cycle(a, 95)
	}
	h.watching(a)
	a.burst(700 * mib)
	h.run(5, true)
	a.set(func() { a.live, a.dirty = 200*mib, 0 })
	for s := range 110 {
		h.run(1, true)
		h.watching(a)
		a.beat()
		time.Sleep(2 * time.Millisecond) // The heartbeat is handled by another goroutine.
		if st := h.state("a"); s > 20 && strings.Contains(st.Decision, "raised") && strings.Contains(st.Decision, "quiet periods") {
			if s < 80 || s > 97 {
				t.Errorf("grew %d s into a quiet period of 95 s", s)
			}
			return
		}
	}
	t.Errorf("never grew ahead: %v, %+v", h.seen(), h.state("a"))
}

func TestDecisionsAreExplainedAndSurviveARestart(t *testing.T) {
	t.Parallel()
	h, _ := one(t, nil)
	h.run(14, true)
	h.run(12, true) // Text alone is saved with the next periodic status update.
	want := "memory request lowered from 1024 to 263 MiB: need did not exceed 200 MiB in the last 10s"
	if s := h.state("a"); s.Decision != want || s.DecidedAt == nil {
		t.Fatalf("decision %q at %v", s.Decision, s.DecidedAt)
	}
	h.startOperator()
	h.run(12, true)
	if s := h.state("a"); s.Decision != want {
		t.Errorf("after a restart: %q", s.Decision)
	}
}

func TestMissedObjectiveGivesMemoryBack(t *testing.T) {
	t.Parallel()
	h, _ := one(t, func(s *reclaimv1.ReclaimPolicySpec) {
		s.Guard = &reclaimv1.Guard{Query: "p99", Max: resource.MustParse("50m")}
	})
	latency, broken := 0.01, error(nil)
	h.r.Query = func(context.Context, string) (float64, error) { return latency, broken }
	h.run(14, true)
	h.wantPatches(shrunk)
	latency = 0.3
	h.run(20, true)
	h.wantPatches(shrunk, "a 1024 1024")
	latency = 0.01
	h.run(200, true)
	h.wantPatches(shrunk, "a 1024 1024") // Five minutes of rest.
	if s := h.state("a"); s.Reason != "ObjectiveMissed" {
		t.Errorf("state %+v", s)
	}
	h.run(150, true)
	h.wantPatches(shrunk, "a 1024 1024", shrunk)
}

func TestUnreadableObjectiveStopsShrinksOnly(t *testing.T) {
	t.Parallel()
	for name, query := range map[string]func(context.Context, string) (float64, error){
		"no Prometheus configured": nil,
		"no answer":                func(context.Context, string) (float64, error) { return 0, errors.New("down") },
	} {
		h, a := one(t, func(s *reclaimv1.ReclaimPolicySpec) {
			s.Guard = &reclaimv1.Guard{Query: "p99", Max: resource.MustParse("1")}
		})
		h.r.Query = query
		h.run(60, true)
		if got := h.seen(); len(got) != 0 {
			t.Errorf("%s: changed the pod: %v", name, got)
		}
		if s := h.state("a"); s.Reason != "ObjectiveUnknown" {
			t.Errorf("%s: %+v", name, s)
		}
		_ = a
	}
}

func TestNodeLimitFollowsJointUse(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testPolicy(manyShrinks), testNode("n1", "4Gi"), podOn("n1", "a", "1.1.1.1"), podOn("n1", "b", "1.1.1.2"), podOn("n1", "c", "1.1.1.3"))
	h.r.MaxNodeSavingsPercent, h.r.NodeSavingsCeilingPercent, h.r.NodeHistory = 10, 60, 2*time.Minute
	for _, ip := range []string{"1.1.1.1", "1.1.1.2", "1.1.1.3"} {
		h.agent(ip, 200*mib, 700*mib)
	}
	h.run(100, true)
	if got := h.freed("n1"); got > 410*mib {
		t.Fatalf("%d MiB freed before the node was known, the fixed limit is 409", got/mib)
	}
	// The peak in the history includes the start, when nothing was known about the pods and they counted
	// in full. It has to pass first.
	h.run(260, true)
	if got := h.freed("n1"); got < 1500*mib || got > 3072*mib-1500*mib+409*mib {
		t.Errorf("%d MiB freed, of 3072, while two pods with 200 and one with 900 MiB used 1300 together", got/mib)
	}
	// What a purge could free counts as used until it is. Once it is gone, there is more to give.
	for _, a := range h.agents {
		a.set(func() { a.dirty = 0 })
	}
	h.run(300, true)
	if got := h.freed("n1"); got < 2200*mib {
		t.Errorf("only %d MiB freed although the pods used no more than 600 of 3072 for longer than the history", got/mib)
	}
}
