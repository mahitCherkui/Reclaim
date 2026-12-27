package diagnose

import (
	"math"
	"math/rand"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
)

const mib = 1 << 20

// services are containers with a known reason to grow. f runs from 0 to 1 over the observation.
var services = map[Cause][]func(f float64, r *rand.Rand) Sample{
	Steady: {
		func(_ float64, r *rand.Rand) Sample { return service(200+noise(r, 5), 10, 20+noise(r, 5), 5, 10) },
		// Bursts of the same size all along, with the allocator holding on to them.
		func(_ float64, r *rand.Rand) Sample { return service(64+burst(r, 400), 10, 300+noise(r, 50), 5, 10) },
		// A random walk of a few percent around one level.
		func(f float64, r *rand.Rand) Sample { return service(200+8*math.Sin(20*f)+noise(r, 4), 10, 10, 5, 10) },
	},
	PossibleLeak: {
		func(f float64, r *rand.Rand) Sample { return service(100+150*f+noise(r, 5), 10, 20, 5, 10) },
		// Hidden below bursts much larger than itself.
		func(f float64, r *rand.Rand) Sample {
			return service(100+60*f+burst(r, 400), 10, 200+noise(r, 50), 5, 10)
		},
	},
	WorkingSet: {
		func(f float64, r *rand.Rand) Sample { return service(100+200*min(1, 3*f)+noise(r, 5), 10, 20, 5, 10) },
		func(f float64, r *rand.Rand) Sample {
			return service(100+200*(1-math.Exp(-8*f))+noise(r, 5), 10, 20, 5, 10)
		},
	},
	Spikes: {func(f float64, r *rand.Rand) Sample { return service(64+burst(r, 100+400*f), 10, 20, 5, 10) }},
	Fragmentation: {
		func(f float64, r *rand.Rand) Sample { return service(100+noise(r, 5), 10+120*f, 20, 5, 10) },
		// One reading in five comes while work fills the holes, and some data stays behind with them.
		func(f float64, r *rand.Rand) Sample {
			if r.Float64() < 0.2 {
				return service(100+160*f, 0, 20, 5, 10)
			}
			return service(100+40*f+noise(r, 5), 10+120*f, 20, 5, 10)
		},
	},
	AllocatorRetained: {func(f float64, r *rand.Rand) Sample { return service(100+noise(r, 5), 10, 20+200*f, 5, 10) }},
	PageCache:         {func(f float64, r *rand.Rand) Sample { return service(100+noise(r, 5), 10, 20, 5+300*min(1, 2*f), 10) }},
	SharedMemory:      {func(f float64, r *rand.Rand) Sample { return with(service(100+noise(r, 5), 10, 20, 5, 10), 150*f, 5) }},
	KernelMemory:      {func(f float64, r *rand.Rand) Sample { return with(service(100+noise(r, 5), 10, 20, 5, 10), 0, 5+100*f) }},
	OutsideHeap:       {func(f float64, r *rand.Rand) Sample { return service(100+noise(r, 5), 10, 20, 5, 10+150*f) }},
}

func with(s Sample, sharedMiB, kernelMiB float64) Sample {
	s.Shared, s.Kernel = int64(sharedMiB*mib), int64(kernelMiB*mib)
	s.Current += s.Shared + s.Kernel
	return s
}

func noise(r *rand.Rand, size float64) float64 { return size * r.NormFloat64() }

func burst(r *rand.Rand, size float64) float64 {
	if r.Float64() < 0.2 {
		return size * (0.5 + r.Float64()/2)
	}
	return 0
}

func service(app, frag, held, file, other float64) Sample {
	b := func(v float64) int64 { return int64(max(0, v) * mib) }
	return Sample{Current: b(app) + b(frag) + b(held) + b(file) + b(other), Allocated: b(app), Active: b(app) + b(frag), Reclaimable: b(held), File: b(file)}
}

func diagnose(shape func(float64, *rand.Rand) Sample, seed int64, length time.Duration) Finding {
	r, rec := rand.New(rand.NewSource(seed)), NewRecorder(10*time.Second)
	for at := time.Duration(0); at < length; at += time.Second {
		rec.Add(time.Unix(0, 0).Add(at), shape(float64(at)/float64(length), r))
		if at%(length/40) < time.Second { // The operator looks regularly too.
			rec.Diagnose()
		}
	}
	return rec.Diagnose()
}

// The noise differs between seeds and the lengths fill the buckets differently.
func TestKnownCauses(t *testing.T) {
	falseLeaks, others := 0, 0
	for want, shapes := range services {
		right, total := 0, 0
		wrong := map[Cause]int{}
		for _, shape := range shapes {
			for seed := range int64(20) {
				for _, length := range []time.Duration{10 * time.Minute, time.Hour} {
					got := diagnose(shape, seed, length).Cause
					total++
					if got == want {
						right++
					} else {
						wrong[got]++
					}
					if want != PossibleLeak {
						others++
						if got == PossibleLeak {
							falseLeaks++
						}
					}
				}
			}
		}
		t.Logf("%-18s %3d of %3d right, wrong: %v", want, right, total, wrong)
		if want == PossibleLeak { // Growth that shows late is not called a leak yet, which is right.
			if right*4 < total*3 {
				t.Errorf("only %d of %d leaks named", right, total)
			}
			right += wrong[Growing]
		}
		if right*10 < total*9 {
			t.Errorf("%s: only %d of %d recognized; instead %v", want, right, total, wrong)
		}
	}
	t.Logf("false leaks: %d of %d", falseLeaks, others)
	if falseLeaks*50 > others {
		t.Errorf("%d of %d healthy services were called leaks", falseLeaks, others)
	}
}

func TestTooLittleDataSaysSo(t *testing.T) {
	if f := diagnose(services[PossibleLeak][0], 1, time.Minute); f.Cause != Learning {
		t.Errorf("got %+v after a minute", f)
	}
	if f := NewRecorder(time.Second).Diagnose(); f.Cause != Learning {
		t.Errorf("got %+v without data", f)
	}
}

func TestLongLivesStayCheap(t *testing.T) {
	r := NewRecorder(10 * time.Second)
	for i := range 100_000 { // A leak of 1 MiB an hour for 7 weeks.
		at := time.Duration(i) * 43 * time.Second
		r.Add(time.Unix(0, 0).Add(at), service(200+at.Hours(), 10, 20, 5, 10))
		if i%1000 == 0 {
			r.Diagnose()
		}
	}
	f := r.Diagnose()
	if len(r.buckets) > bucketCount || f.Cause != PossibleLeak || f.PerHour < mib*8/10 || f.PerHour > mib*12/10 {
		t.Errorf("got %+v with %d buckets", f, len(r.buckets))
	}
}

// Memory that wanders around a level without growing. The first value says a lot about the next, which
// a trend test that expects independent values mistakes for a trend. What counts is whether it is ever
// called a leak, not only at the end.
func TestWanderingIsNoLeak(t *testing.T) {
	const runs = 100
	var once, ever, sure atomic.Int32
	var g errgroup.Group
	g.SetLimit(runtime.GOMAXPROCS(0))
	for seed := range int64(runs) {
		g.Go(func() error {
			r, rec, level := rand.New(rand.NewSource(seed)), NewRecorder(10*time.Second), 0.0
			keep := math.Exp(-5.0 / 300) // correlated over five minutes
			looked, named, certain := false, false, false
			for at := time.Duration(0); at < 24*time.Hour; at += 5 * time.Second {
				level = keep*level + math.Sqrt(1-keep*keep)*30*r.NormFloat64()
				rec.Add(time.Unix(0, 0).Add(at), service(300+level, 10, 20, 5, 10))
				if at%(2*time.Minute) == 0 {
					f := rec.Diagnose()
					looked = looked || f.Cause == Growing
					named = named || f.Cause == PossibleLeak
					certain = certain || f.Cause == PossibleLeak && f.Confidence > 0.95
				}
			}
			for n, yes := range map[*atomic.Int32]bool{&once: looked, &ever: named, &sure: certain} {
				if yes {
					n.Add(1)
				}
			}
			return nil
		})
	}
	_ = g.Wait()
	t.Logf("of %d services watched for a day, %d looked like a leak at some moment, %d were called one, %d with the confidence that the alert needs", runs, once.Load(), ever.Load(), sure.Load())
	if ever.Load() > runs/10 || sure.Load() > runs/50 {
		t.Error("too many false alarms")
	}
}

func TestADailyRhythmIsNeverACertainLeak(t *testing.T) {
	rec := NewRecorder(10 * time.Second)
	for at := time.Duration(0); at < 5*day; at += 10 * time.Second {
		level := 300 - 100*math.Cos(2*math.Pi*at.Hours()/24)
		rec.Add(time.Unix(0, 0).Add(at), service(level, 10, 20, 5, 10))
		if at%(10*time.Minute) == 0 {
			if f := rec.Diagnose(); f.Cause == PossibleLeak && f.Confidence > unproven {
				t.Fatalf("after %s: %+v", at, f)
			}
		}
	}
}
