package sim

import (
	"reflect"
	"testing"
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

var (
	bounds = policy.Bounds{Min: 128 * mib, Max: 768 * mib, HeadroomPercent: 20, MinShrinkPercent: 10, GrowAtPercent: 80}
	shape  = Shape{Live: 64 * mib, Burst: 400 * mib, Hold: 10 * time.Second, Ramp: time.Second, Unit: 10 * time.Minute, Length: 3 * time.Hour}
	react  = Policy{Bounds: bounds, Window: 5 * time.Minute, Cooldown: 2 * time.Minute, ResizeTimeout: time.Minute, Fixed: true}
)

func learn(p Policy) Policy {
	p.Adaptive, p.PreGrow = true, true
	return p
}

func trace(t *testing.T, pattern string, seed int64) Trace {
	t.Helper()
	tr, err := Generate(pattern, shape, seed)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestSameInputSameResult(t *testing.T) {
	for _, p := range Patterns {
		a, b := Run(trace(t, p, 3), learn(react), DefaultWorld(), true), Run(trace(t, p, 3), learn(react), DefaultWorld(), true)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s differs between runs", p)
		}
	}
	if _, err := Generate("nope", shape, 1); err == nil {
		t.Error("want an error")
	}
}

func TestBasics(t *testing.T) {
	off := react
	off.Off = true
	if r := Run(trace(t, "periodic", 1), off, DefaultWorld(), false); int64(r.Reserved) != 768*mib || r.Shrinks+r.Growths != 0 {
		t.Errorf("fixed: %+v", r)
	}
	r := Run(trace(t, "steady", 1), react, DefaultWorld(), false)
	need := float64(trace(t, "steady", 1)[0].Need) // It is planned for with 5% to spare below 80% of the request.
	if r.Shrinks != 1 || r.Growths != 0 || r.Reserved < need*1.05/0.8 || r.Reserved > need*1.05/0.8*1.07 {
		t.Errorf("steady: %+v", r)
	}
	follow := react
	follow.Fixed = false
	if r := Run(trace(t, "periodic", 1), follow, DefaultWorld(), false); r.OverLimit == 0 {
		t.Error("a fast burst against a lowered limit must show as an OOM kill")
	}
	if r := Run(trace(t, "periodic", 1), react, DefaultWorld(), false); r.OverLimit != 0 {
		t.Error("a fixed limit is never crossed here")
	}
}

// What the learned strategy is for, against the fair alternative: a fixed wait as long as the break-even
// time. It resizes less often and reserves a little more.
func TestLearnedResizesLessThanAShortWait(t *testing.T) {
	short := react
	short.Window = 2 * time.Minute
	reserved, resizes := [2]float64{}, [2]int{}
	for _, p := range Patterns {
		for seed := range int64(5) {
			for i, policy := range []Policy{short, learn(react)} {
				r := Run(trace(t, p, seed), policy, DefaultWorld(), false)
				reserved[i] += r.Reserved / mib / float64(5*len(Patterns))
				resizes[i] += r.Shrinks + r.Growths
			}
		}
	}
	t.Logf("reserved %.0f and %.0f MiB, resizes %d and %d", reserved[0], reserved[1], resizes[0], resizes[1])
	if reserved[1] > 1.08*reserved[0] || float64(resizes[1]) > 0.92*float64(resizes[0]) {
		t.Error("learning brings nothing")
	}
}

func TestLearnedLimitFitsMoreOnlyWhereItIsSafe(t *testing.T) {
	run := func(pattern string, same bool, n Node) NodeResult {
		var traces []Trace
		for i := range int64(30) {
			if same {
				i = 0
			}
			s := shape
			s.Burst, s.Length = 600*mib, 6*time.Hour
			tr, err := Generate(pattern, s, i)
			if err != nil {
				t.Fatal(err)
			}
			traces = append(traces, tr)
		}
		n.Allocatable, n.Arrive = 8*1024*mib, time.Minute
		return RunNode(traces, react, DefaultWorld(), n)
	}
	static := Node{LimitPercent: 15}
	joint := Node{LimitPercent: 15, Joint: true, Horizon: 2 * time.Hour, CeilingPercent: 60}
	if s, j := run("random", false, static), run("random", false, joint); j.MostPods <= s.MostPods || j.Overfull > 0 {
		t.Errorf("independent bursts: %+v fixed, %+v learned", s, j)
	}
	if s, j := run("random", true, static), run("random", true, joint); j.MostPods > s.MostPods || j.Overfull > 0 {
		t.Errorf("bursts together: %+v fixed, %+v learned", s, j)
	}
}

// Kills are decided within fractions of a second. If a finer step changed their number, it would say more
// about the simulator than about the policy.
func TestFollowDoesNotDependOnTheStep(t *testing.T) {
	follow, slow := react, shape
	follow.Fixed, slow.Ramp = false, 5*time.Second
	tr, err := Generate("periodic", slow, 1)
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, apply := range []time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second, 10 * time.Second} {
		var kills []int
		for _, step := range []time.Duration{250 * time.Millisecond, 50 * time.Millisecond, 25 * time.Millisecond, 10 * time.Millisecond} {
			w := DefaultWorld()
			w.Step, w.Apply = step, apply
			kills = append(kills, Run(tr, follow, w, false).OverLimit)
		}
		t.Logf("%v: %v", apply, kills)
		for _, k := range kills {
			if k != kills[0] {
				t.Errorf("resizes applied after %v: %v kills with ever finer steps", apply, kills)
				break
			}
		}
		if kills[0] < last {
			t.Errorf("slower resizes, fewer kills: %d after %d", kills[0], last)
		}
		last = kills[0]
	}
}
