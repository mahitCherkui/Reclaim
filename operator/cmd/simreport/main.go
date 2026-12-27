// Command simreport checks the simulator against recorded cluster runs, compares policies in it, and
// writes the raw numbers and a page about them. Everything on the page is computed here.
package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mahitCherkui/reclaim/operator/internal/sim"
)

const (
	seeds       = 10
	shortWindow = "Reactive, 2 min"
)

type spread struct {
	Mean float64 `json:"mean"`
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

func spreadOf(v []float64) spread {
	s := spread{Low: slices.Min(v), High: slices.Max(v)}
	for _, x := range v {
		s.Mean += x / float64(len(v))
	}
	return s
}

// outcome is one policy on one kind of traffic, over all seeds.
type outcome struct {
	Traffic     string  `json:"traffic"`
	Policy      string  `json:"policy"`
	ReservedMiB spread  `json:"reserved_mib"`
	UsedMiB     float64 `json:"used_mib"`
	FaultedGiB  float64 `json:"faulted_gib"`
	Resizes     float64 `json:"resizes"`
	OOMKills    float64 `json:"oom_kills"`
	Predicted   float64 `json:"growths_ahead"`
	Right       float64 `json:"growths_ahead_right"`
}

type variant struct {
	name string
	p    sim.Policy
}

// defaults are the timings a new policy gets.
func defaults(fixed bool) sim.Policy {
	p := benchPolicy()
	p.Window, p.Cooldown, p.ResizeTimeout, p.Fixed = 5*time.Minute, 2*time.Minute, time.Minute, fixed
	return p
}

func with(p sim.Policy, change func(*sim.Policy)) sim.Policy {
	change(&p)
	return p
}

var shape = sim.Shape{Live: 64 * mib, Burst: 400 * mib, Hold: 10 * time.Second, Ramp: time.Second, Unit: 10 * time.Minute, Length: 8 * time.Hour}

func compare(variants []variant, traffic []string, shape sim.Shape, w sim.World) (out []outcome, err error) {
	for _, name := range traffic {
		for _, v := range variants {
			var reserved []float64
			o := outcome{Traffic: name, Policy: v.name}
			for seed := range int64(seeds) {
				trace, err := sim.Generate(name, shape, seed)
				if err != nil {
					return nil, err
				}
				r := sim.Run(trace, v.p, w, false)
				reserved = append(reserved, r.Reserved/mib)
				o.UsedMiB += r.Used / mib / seeds
				o.FaultedGiB += r.Faulted / mib / 1024 / seeds
				o.Resizes += float64(r.Shrinks+r.Growths) / seeds
				o.OOMKills += float64(r.OverLimit) / seeds
				o.Predicted += float64(r.PreGrowths) / seeds
				o.Right += float64(r.Hits) / seeds
			}
			o.ReservedMiB = spreadOf(reserved)
			out = append(out, o)
		}
	}
	return out, nil
}

// nodeOutcome is one limit on one node, over all seeds.
type nodeOutcome struct {
	Bursts   string  `json:"bursts"`
	Limit    string  `json:"limit"`
	MostPods float64 `json:"most_pods"`
	Overfull float64 `json:"overfull"` // times the pods held more than the node has
	Affected int     `json:"runs_overfull"`
	Runs     int     `json:"runs"`
	Resizes  float64 `json:"resizes"`
}

func nodes() (out []nodeOutcome, err error) {
	const pods, runs = 40, 20
	s := shape
	s.Burst = 600 * mib
	for _, bursts := range []string{"independent", "together", "together once, after 7 h"} {
		for _, l := range []struct {
			name string
			node sim.Node
		}{
			{"none", sim.Node{}},
			{"15% (default)", sim.Node{LimitPercent: 15}},
			{"60%", sim.Node{LimitPercent: 60}},
			{"learned, 1 h", sim.Node{LimitPercent: 15, Joint: true, Horizon: time.Hour, CeilingPercent: 60}},
			{"learned, 2 h", sim.Node{LimitPercent: 15, Joint: true, Horizon: 2 * time.Hour, CeilingPercent: 60}},
			{"learned, 4 h", sim.Node{LimitPercent: 15, Joint: true, Horizon: 4 * time.Hour, CeilingPercent: 60}},
			{"learned, 2 h, no ceiling", sim.Node{LimitPercent: 15, Joint: true, Horizon: 2 * time.Hour, CeilingPercent: 1000}},
		} {
			o := nodeOutcome{Bursts: bursts, Limit: l.name, Runs: runs}
			results := make([]sim.NodeResult, runs)
			var g errgroup.Group
			g.SetLimit(runtime.GOMAXPROCS(0))
			one := func(run int64) error {
				var traces []sim.Trace
				for i := range int64(pods) {
					seed := 100*(run+1) + i
					if bursts == "together" {
						seed = 100 * (run + 1)
					}
					t, err := sim.Generate("random", s, seed)
					if err != nil {
						return err
					}
					if bursts == "together once, after 7 h" {
						for j := range t {
							if t[j].At >= 7*time.Hour && t[j].At < 7*time.Hour+20*time.Second {
								t[j].Need = s.Live + s.Burst
							}
						}
					}
					traces = append(traces, t)
				}
				node := l.node
				node.Allocatable, node.Arrive = 8*1024*mib, time.Minute
				results[run] = sim.RunNode(traces, defaults(true), sim.DefaultWorld(), node)
				return nil
			}
			for run := range int64(runs) {
				g.Go(func() error { return one(run) })
			}
			if err := g.Wait(); err != nil {
				return nil, err
			}
			for _, r := range results {
				if r.Overfull > 0 {
					o.Affected++
				}
				o.MostPods += float64(r.MostPods) / runs
				o.Overfull += float64(r.Overfull) / runs
				o.Resizes += float64(r.Shrinks+r.Growths) / runs
			}
			out = append(out, o)
		}
	}
	return out, nil
}

// endurance repeats the Follow half of bench/reliability.py, whose kills were counted on a cluster.
func endurance() (out []outcome) {
	const step, every, ramp, hold = 50 * time.Millisecond, 18 * time.Second, 3 * time.Second, 500 * time.Millisecond
	var trace sim.Trace
	for at := time.Duration(0); at < 15*time.Minute; at += step {
		need := int64(32 * mib)
		switch in := at % every; {
		case in < ramp:
			need += int64(200 * mib * in.Seconds() / ramp.Seconds())
		case in < ramp+hold:
			need += 200 * mib
		}
		trace = append(trace, sim.Point{At: at, Need: need})
	}
	p := benchPolicy()
	p.Bounds.Min, p.Bounds.Max, p.Window, p.Cooldown, p.Fixed = 64*mib, 320*mib, 3*time.Second, 5*time.Second, false
	w := sim.DefaultWorld()
	w.Sync = 2 * time.Second
	for _, w.Apply = range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 150 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond} {
		out = append(out, outcome{Traffic: "endurance", Policy: w.Apply.String(), OOMKills: float64(sim.Run(trace, p, w, false).OverLimit)})
	}
	return out
}

type report struct {
	Validation  []comparison  `json:"validation"`
	Defaults    []comparison  `json:"validation_default_timings"`
	Pairs       []pair        `json:"learned_against_reactive"`
	Fixed       []outcome     `json:"fixed_limit"`
	Follow      []outcome     `json:"follow"`
	BreakEven   []outcome     `json:"break_even"`
	Delay       []outcome     `json:"resize_delay"`
	Endurance   []outcome     `json:"endurance"`
	TwiceAsMany []outcome     `json:"twice_the_bursts"`
	Nodes       []nodeOutcome `json:"nodes"`
}

func build(recordedRuns, defaultTimings string) (r report, err error) {
	if r.Validation, r.Pairs, err = validate(recordedRuns, benchPolicy()); err != nil {
		return r, err
	}
	if r.Defaults, _, err = validate(defaultTimings, defaults(true)); err != nil {
		return r, err
	}
	reactive := defaults(true)
	// The fair comparison: a fixed wait as long as the break-even time that Learned is given.
	short := with(reactive, func(p *sim.Policy) { p.Window = 2 * time.Minute })
	if r.Fixed, err = compare([]variant{
		{"Reactive", reactive}, {shortWindow, short}, {"Learned", learned(reactive)},
		{"Learned, keeping spare pages", with(learned(reactive), func(p *sim.Policy) { p.Keep = true })},
	}, sim.Patterns, shape, sim.DefaultWorld()); err != nil {
		return r, err
	}
	follow := defaults(false)
	if r.Follow, err = compare([]variant{{"Reactive", follow}, {"Learned", learned(follow)},
		{"Learned timing as well (not offered)", with(learned(follow), func(p *sim.Policy) { p.Adaptive = true })}}, sim.Patterns, shape, sim.DefaultWorld()); err != nil {
		return r, err
	}
	var sweep []variant
	for _, b := range []time.Duration{15 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour} {
		sweep = append(sweep, variant{b.String(), with(learned(reactive), func(p *sim.Policy) { p.BreakEven = b })})
	}
	if r.BreakEven, err = compare(sweep, []string{"random"}, shape, sim.DefaultWorld()); err != nil {
		return r, err
	}
	for _, d := range []time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second, 10 * time.Second} {
		w, slow := sim.DefaultWorld(), shape
		w.Apply, slow.Ramp = d, 5*time.Second
		o, err := compare([]variant{{"Reactive, " + d.String(), follow}, {"Learned, " + d.String(), learned(follow)}}, []string{"periodic"}, slow, w)
		if err != nil {
			return r, err
		}
		r.Delay = append(r.Delay, o...)
	}
	r.Endurance = endurance()
	twice := shape
	twice.Unit /= 2
	if r.TwiceAsMany, err = compare([]variant{{"Reactive", reactive}, {"Learned", learned(reactive)}}, []string{"periodic", "random"}, twice, sim.DefaultWorld()); err != nil {
		return r, err
	}
	r.Nodes, err = nodes()
	return r, err
}

// summarize covers the runs in which something happened. Idle ones are easy to get right.
func summarize(list []comparison) (median, worst float64, within10, inRange, busy int) {
	var errs []float64
	for _, c := range list {
		if c.MeasuredGrows == 0 {
			continue
		}
		busy++
		e := math.Abs(c.ErrorPercent)
		errs = append(errs, e)
		if e <= 10 {
			within10++
		}
		if c.LowMiB <= c.MeasuredMiB && c.MeasuredMiB <= c.HighMiB {
			inRange++
		}
		worst = max(worst, e)
	}
	slices.SortFunc(errs, cmp.Compare)
	if len(errs) > 0 {
		median = (errs[(len(errs)-1)/2] + errs[len(errs)/2]) / 2
	}
	return median, worst, within10, inRange, busy
}

func run() error {
	in := flag.String("recorded", "../results/bench-learned.json", "runs of bench/memory.py to check the simulator against")
	def := flag.String("recorded-defaults", "../results/bench-memory-defaults.json", "the same with the default timings")
	raw := flag.String("json", "../results/sim.json", "where to write the numbers")
	page := flag.String("page", "../docs/simulation.md", "where to write the page")
	flag.Parse()
	r, err := build(*in, *def)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*raw, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(*page, []byte(r.markdown()), 0o644)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "simreport:", err)
		os.Exit(1)
	}
}
