package main

import (
	"testing"
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/sim"
)

func TestSpreadOf(t *testing.T) {
	if s := spreadOf([]float64{3, 1, 2}); s.Low != 1 || s.High != 3 || s.Mean < 1.999 || s.Mean > 2.001 {
		t.Errorf("%+v", s)
	}
}

func TestCompareRunsEveryPolicyOnEveryTraffic(t *testing.T) {
	small := shape
	small.Length = time.Hour
	variants := []variant{{"Reactive", defaults(true)}, {"none", with(defaults(true), func(p *sim.Policy) { p.Window = 24 * time.Hour })}}
	got, err := compare(variants, []string{"periodic", "steady"}, small, sim.DefaultWorld())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("%d outcomes, want 4", len(got))
	}
	for i := 0; i < len(got); i += 2 {
		reactive, none := got[i], got[i+1]
		if reactive.ReservedMiB.Mean >= none.ReservedMiB.Mean || none.Resizes != 0 {
			t.Errorf("%s: a policy that shrinks must reserve less than one that never does: %+v, %+v", reactive.Traffic, reactive, none)
		}
	}
	if _, err := compare(variants, []string{"no such traffic"}, small, sim.DefaultWorld()); err == nil {
		t.Error("unknown traffic must be an error")
	}
}

func TestRecordedPeakMayEndEarlier(t *testing.T) {
	r := recorded{Need: [][2]float64{{0, 60}, {1, 400}, {2, 60}, {3, 70}}}
	late, early := r.trace(0), r.trace(0.5)
	for i := range late {
		want := late[i].At
		if i == 3 { // the fall from 400 to 60
			want -= 500 * time.Millisecond
		}
		if early[i].At != want || early[i].Need != late[i].Need {
			t.Errorf("point %d: %+v, want it at %v", i, early[i], want)
		}
	}
}

func TestSummarize(t *testing.T) {
	median, worst, within, inRange, busy := summarize([]comparison{
		{MeasuredMiB: 100, LowMiB: 90, HighMiB: 110, ErrorPercent: 5, MeasuredGrows: 1},
		{MeasuredMiB: 100, LowMiB: 150, HighMiB: 160, ErrorPercent: -55, MeasuredGrows: 1},
		{MeasuredMiB: 100, ErrorPercent: 1}, // idle
	})
	if median != 30 || worst != 55 || within != 1 || inRange != 1 || busy != 2 {
		t.Errorf("median %v, worst %v, within %d, in range %d, busy %d", median, worst, within, inRange, busy)
	}
}
