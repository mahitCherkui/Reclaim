package machine

import (
	"math/rand"
	"testing"
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

const mib = 1 << 20

var (
	t0  = time.Unix(1000, 0)
	cfg = Config{
		Bounds:        policy.Bounds{Min: 128 * mib, Max: 1024 * mib, HeadroomPercent: 20, MinShrinkPercent: 10, GrowAtPercent: 80},
		Cooldown:      time.Minute,
		ResizeTimeout: 30 * time.Second,
		BackoffBase:   10 * time.Second,
		BackoffMax:    time.Minute,
	}
	shrinkTick = Tick{Request: 1000 * mib, Applied: true, Proposal: 300 * mib, CanShrink: true}
)

func at(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

// step fails the test unless the transition is the expected one.
func step(t *testing.T, s State, e Event, now time.Time, phase Phase, action Action) State {
	t.Helper()
	next, got := Next(s, e, cfg, now)
	if next.Phase != phase || got != action {
		t.Fatalf("%s + %T = %s/%d (%s), want %s/%d", s.Phase, e, next.Phase, got, next.Reason, phase, action)
	}
	return next
}

func resizing(t *testing.T) State {
	s := step(t, State{Phase: Stable}, shrinkTick, at(0), Purging, Purge)
	s = step(t, s, PurgeDone{}, at(0), Verifying, Verify)
	return step(t, s, Verified{Current: 200 * mib}, at(0), Resizing, Resize)
}

func TestSuccessfulShrink(t *testing.T) {
	s := resizing(t)
	if s.Target != 300*mib || s.Previous != 1000*mib {
		t.Fatalf("target %d previous %d", s.Target/mib, s.Previous/mib)
	}
	s = step(t, s, Tick{Request: 300 * mib}, at(1), Resizing, None)
	s = step(t, s, Tick{Request: 300 * mib, Applied: true}, at(2), Cooldown, None)
	again := Tick{Request: 300 * mib, Applied: true, Proposal: 128 * mib, CanShrink: true}
	s = step(t, s, again, at(61), Cooldown, None)
	step(t, s, again, at(62), Purging, Purge)
}

func TestVerifyRaisesOrAbandonsTheTarget(t *testing.T) {
	s := step(t, State{Phase: Stable}, shrinkTick, at(0), Purging, Purge)
	s = step(t, s, PurgeDone{}, at(0), Verifying, Verify)
	raised := step(t, s, Verified{Current: 500 * mib}, at(0), Resizing, Resize)
	if raised.Target != 657*mib {
		t.Errorf("target = %d MiB, want 657", raised.Target/mib)
	}
	if b := step(t, s, Verified{Current: 990 * mib}, at(0), Backoff, None); b.Reason != "UsageAboveTarget" {
		t.Error(b.Reason)
	}
}

func TestTimeoutAndInfeasibleUndo(t *testing.T) {
	s := resizing(t)
	waiting := Tick{Request: 300 * mib, Problem: "InProgressError"}
	step(t, s, waiting, at(29), Resizing, None)
	if b := step(t, s, waiting, at(30), Backoff, Undo); b.Reason != "InProgressError" || b.Previous != 1000*mib {
		t.Errorf("%+v", b)
	}
	step(t, s, Tick{Request: 300 * mib, Infeasible: true}, at(1), Backoff, Undo)
	step(t, s, Failed{"PatchRejected"}, at(1), Backoff, None) // Nothing was changed.
}

func TestBackoffDoublesAndIsCapped(t *testing.T) {
	s := State{Phase: Stable}
	now := t0
	for _, want := range []time.Duration{10, 20, 40, 60, 60} {
		s = step(t, s, shrinkTick, now, Purging, Purge)
		s = step(t, s, Failed{"PurgeFailed"}, now, Backoff, None)
		if got := s.NotBefore.Sub(now); got != want*time.Second {
			t.Fatalf("backoff %v, want %vs", got, int(want))
		}
		now = s.NotBefore
	}
}

func TestGrowthInterruptsEveryPhase(t *testing.T) {
	for _, p := range []Phase{Stable, Purging, Verifying, Resizing, Cooldown, Backoff} {
		s := State{Phase: p, Target: 300 * mib, Previous: 1000 * mib, Failures: 3, NotBefore: at(999)}
		s = step(t, s, Grow{Request: 300 * mib, Target: 1024 * mib}, at(1), Resizing, Resize)
		// Results of the interrupted shrink arrive late and must be ignored.
		s = step(t, s, PurgeDone{}, at(1), Resizing, None)
		s = step(t, s, Verified{Current: 1}, at(1), Resizing, None)
		// A growth that cannot be applied is never undone.
		s = step(t, s, Tick{Request: 1024 * mib, Infeasible: true, Problem: "Infeasible"}, at(999), Resizing, None)
		step(t, s, Tick{Request: 1024 * mib, Applied: true}, at(1000), Cooldown, None)
	}
}

func TestUnsatisfiableGrowthIsReplacedOnceTheNeedPasses(t *testing.T) {
	s := step(t, State{Phase: Stable}, Grow{Request: 300 * mib, Target: 1024 * mib}, at(0), Resizing, Resize)
	pending := Tick{Request: 1024 * mib, Infeasible: true, Proposal: 300 * mib, CanShrink: true}
	s = step(t, s, pending, at(29), Resizing, None)
	if s = step(t, s, pending, at(30), Purging, Purge); s.Growing {
		t.Error("still marked as growing")
	}
}

func TestOperatorRestart(t *testing.T) {
	// Died after asking for a purge: nothing was changed, so start again.
	step(t, State{Phase: Purging, Target: 300 * mib}, Tick{Request: 1000 * mib, Applied: true}, at(5), Stable, None)
	// Died after patching but before saving state: wait for the resize it finds.
	step(t, State{}, Tick{Request: 300 * mib}, at(5), Cooldown, None)
	// Died while waiting: carry on.
	step(t, resizing(t), Tick{Request: 300 * mib, Applied: true}, at(5), Cooldown, None)
}

func TestOscillationLengthensTheCooldown(t *testing.T) {
	s, now := State{Phase: Stable}, t0
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 16} {
		if i > 0 { // Shrink, then grow again straight away.
			s = step(t, s, shrinkTick, now, Purging, Purge)
			s = step(t, s, PurgeDone{}, now, Verifying, Verify)
			s = step(t, s, Verified{Current: 200 * mib}, now, Resizing, Resize)
			s = step(t, s, Tick{Request: 300 * mib, Applied: true}, now, Cooldown, None)
		}
		now = now.Add(time.Second)
		s = step(t, s, Grow{Request: 300 * mib, Target: 1000 * mib}, now, Resizing, Resize)
		s = step(t, s, Tick{Request: 1000 * mib, Applied: true}, now, Cooldown, None)
		if got := s.NotBefore.Sub(now); got != want*time.Minute {
			t.Fatalf("cycle %d: cooldown %v, want %d minutes", i, got, want)
		}
		now = s.NotBefore
	}
	// A growth long after the last shrink clears the penalty.
	s = step(t, s, Grow{Request: 300 * mib, Target: 1000 * mib}, now.Add(time.Hour), Resizing, Resize)
	if s.Regrowths != 0 {
		t.Errorf("regrowths = %d", s.Regrowths)
	}
}

func TestABurstThatGrowsInStepsIsOneRegrowth(t *testing.T) {
	s := State{Phase: Cooldown, ShrunkAt: t0, NotBefore: at(1)}
	for i := range 4 {
		request := int64(200+100*i) * mib
		s = step(t, s, Grow{Request: request, Target: request + 100*mib}, at(1+i), Resizing, Resize)
		s = step(t, s, Tick{Request: request + 100*mib, Applied: true}, at(1+i), Cooldown, None)
	}
	if s.Regrowths != 1 {
		t.Errorf("regrowths = %d after one shrink, want 1", s.Regrowths)
	}
}

func TestExternalResizeIsRespected(t *testing.T) {
	s := step(t, resizing(t), Tick{Request: 700 * mib, Applied: true}, at(1), Cooldown, None)
	if s.Reason != "ExternalResize" {
		t.Error(s.Reason)
	}
}

// Drives the machine with random events and checks what must never happen.
func TestInvariants(t *testing.T) {
	for seed := range int64(300) {
		rng := rand.New(rand.NewSource(seed))
		s, request, now := State{Phase: Stable}, int64(1000*mib), t0
		var lastResize time.Time
		for range 400 {
			now = now.Add(time.Duration(rng.Intn(20000)) * time.Millisecond)
			var e Event
			switch rng.Intn(6) {
			case 0:
				e = PurgeDone{}
			case 1:
				e = Failed{"x"}
			case 2:
				e = Verified{Current: rng.Int63n(1100 * mib)}
			case 3:
				e = Grow{Request: request, Target: min(cfg.Bounds.Max, request+rng.Int63n(300*mib))}
			default:
				e = Tick{Request: request, Applied: rng.Intn(3) > 0, Infeasible: rng.Intn(9) == 0,
					Proposal: cfg.Bounds.Min + rng.Int63n(cfg.Bounds.Max-cfg.Bounds.Min), CanShrink: rng.Intn(2) > 0}
			}
			before := s
			var a Action
			s, a = Next(s, e, cfg, now)
			v, isVerified := e.(Verified)
			_, isGrow := e.(Grow)
			switch a {
			case Resize:
				if s.Target < cfg.Bounds.Min || s.Target > cfg.Bounds.Max {
					t.Fatalf("seed %d: target %d out of bounds", seed, s.Target)
				}
				if s.Target < request && (!isVerified || s.Target <= v.Current) {
					t.Fatalf("seed %d: shrink to %d without verified usage below it", seed, s.Target)
				}
				if isGrow && s.Target < request {
					t.Fatalf("seed %d: growth shrank the pod", seed)
				}
				request, lastResize = s.Target, now
			case Undo:
				if before.Growing {
					t.Fatalf("seed %d: undid a growth", seed)
				}
				request = s.Previous
			case Purge:
				if before.Phase == Cooldown && now.Sub(before.Since) < cfg.Cooldown {
					t.Fatalf("seed %d: shrink during cooldown (%v after resize)", seed, now.Sub(lastResize))
				}
			}
		}
	}
}
