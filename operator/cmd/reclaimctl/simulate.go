package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/mahitCherkui/reclaim/operator/internal/policy"
	"github.com/mahitCherkui/reclaim/operator/internal/sim"
)

// demand is what to replay, and what is known about how it really went.
type demand struct {
	traces   []sim.Trace // one, or one per seed
	source   string
	observed float64 // average request in reality, bytes; 0 if unknown
}

// quantity is a flag such as 768Mi.
type quantity int64

func (q *quantity) String() string {
	return resource.NewQuantity(int64(*q), resource.BinarySI).String()
}
func (q *quantity) Set(s string) error {
	v, err := resource.ParseQuantity(s)
	if err == nil && v.Value() <= 0 {
		err = errors.New("must be positive")
	}
	*q = quantity(v.Value())
	return err
}

func simulate(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("simulate", flag.ContinueOnError)
	low, high, live, burst := quantity(128<<20), quantity(768<<20), quantity(64<<20), quantity(400<<20)
	f.Var(&low, "min", "minMemory of the policy")
	f.Var(&high, "max", "maxMemory of the policy, and the size without Reclaim")
	headroom := f.Int64("headroom", 20, "headroomPercent")
	growAt := f.Int64("grow-at", 80, "growAtPercent")
	minShrink := f.Int64("min-shrink", 10, "minShrinkPercent")
	window := f.Duration("window", 5*time.Minute, "window")
	cooldown := f.Duration("cooldown", 2*time.Minute, "cooldown")
	breakEven := f.Duration("break-even", 0, "breakEven; the cooldown if zero")
	follow := f.Bool("follow", false, "the limit follows the request")

	file := f.String("trace", "", "replay a CSV file of seconds,MiB")
	server := f.String("prometheus", "", "replay what a pod needed, from this Prometheus server")
	pod := f.String("pod", "", "the pod, with -prometheus")
	namespace := f.String("n", "default", "its namespace, with -prometheus")
	last := f.Duration("last", 6*time.Hour, "how far to look back, with -prometheus")
	pattern := f.String("pattern", "random", "a built-in workload: "+strings.Join(sim.Patterns, ", "))
	f.Var(&live, "live", "what the service always needs, for built-in workloads")
	f.Var(&burst, "burst", "what it needs in a burst, for built-in workloads")
	every := f.Duration("every", 10*time.Minute, "typical time between bursts, for built-in workloads")
	hold := f.Duration("hold", 10*time.Second, "length of a burst, for built-in workloads")
	length := f.Duration("length", 8*time.Hour, "time to simulate, for built-in workloads")
	seeds := f.Int64("seeds", 10, "variants of a built-in workload")

	scale := f.Float64("scale", 1, "multiply what is needed beyond the lowest point: 2 is twice the traffic")
	apply := f.Duration("apply", 500*time.Millisecond, "how long Kubernetes takes to apply a resize")
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	b := policy.Bounds{Min: int64(low), Max: int64(high), HeadroomPercent: *headroom, MinShrinkPercent: *minShrink, GrowAtPercent: *growAt}
	switch {
	case f.NArg() > 0:
		return fmt.Errorf("unexpected argument %q", f.Arg(0))
	case b.Min > b.Max:
		return errors.New("-min is larger than -max")
	case *growAt < 1 || *growAt > 100 || *headroom < 0 || *minShrink < 0:
		return errors.New("-grow-at must be 1 to 100, -headroom and -min-shrink at least 0")
	case *window <= 0 || *cooldown <= 0 || *every <= 0 || *hold <= 0 || *length <= 0 || *seeds < 1 || *scale <= 0 || *apply < 0 || *breakEven < 0 || *last <= 0:
		return errors.New("times, -seeds and -scale must be positive")
	case *length > 7*24*time.Hour:
		return errors.New("-length can be at most 168h")
	}

	var d demand
	var err error
	switch {
	case *file != "":
		d, err = fromFile(*file)
	case *server != "":
		d, err = fromPrometheus(ctx, *server, *namespace, *pod, time.Now(), *last)
	default:
		d.source = fmt.Sprintf("built-in workload %q, %d variants", *pattern, *seeds)
		for seed := range *seeds {
			var t sim.Trace
			t, err = sim.Generate(*pattern, sim.Shape{Live: int64(live), Burst: int64(burst), Hold: *hold, Ramp: time.Second, Unit: *every, Length: *length}, seed)
			if err != nil {
				break
			}
			d.traces = append(d.traces, t)
		}
	}
	if err != nil {
		return err
	}
	for _, t := range d.traces {
		scaleUp(t, *scale)
	}

	base := sim.Policy{Bounds: b, Window: *window, Cooldown: *cooldown, BreakEven: *breakEven, ResizeTimeout: time.Minute, Fixed: !*follow}
	off, learned := base, base
	off.Off = true
	learned.PreGrow, learned.Adaptive = true, base.Fixed
	world := sim.DefaultWorld()
	world.Apply = *apply
	tuned := world
	tuned.Decay = time.Second
	return compare(out, d, []arm{
		{"no Reclaim", off, world}, {"no Reclaim, fast decay", off, tuned}, {"Reactive", base, world}, {"Learned", learned, world}})
}

type arm struct {
	name  string
	p     sim.Policy
	world sim.World
}

func compare(out io.Writer, d demand, arms []arm) error {
	fmt.Fprintf(out, "Modeled, not measured: %s, %s each.\n\n", d.source, d.traces[0].Duration().Round(time.Second))
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "POLICY\tRESERVED\tRANGE\tUSED\tRESIZES\tFAULTED IN\tOVER LIMIT")
	for _, a := range arms {
		var runs []sim.Result
		for _, t := range d.traces {
			if len(d.traces) == 1 { // Nothing random but the moments at which syncs and heartbeats fall.
				runs = sim.Phases(t, a.p, a.world)
			} else {
				runs = append(runs, sim.Run(t, a.p, a.world, false))
			}
		}
		var sum sim.Result
		least, most := runs[0].Reserved, runs[0].Reserved
		for _, r := range runs {
			least, most = min(least, r.Reserved), max(most, r.Reserved)
			sum.Reserved, sum.Used, sum.Faulted = sum.Reserved+r.Reserved, sum.Used+r.Used, sum.Faulted+r.Faulted
			sum.Shrinks, sum.OverLimit = sum.Shrinks+r.Shrinks+r.Growths, sum.OverLimit+r.OverLimit
		}
		n := float64(len(runs))
		fmt.Fprintf(tw, "%s\t%.0f MiB\t%.0f-%.0f\t%.0f MiB\t%.0f\t%.1f GiB\t%.1f\n", a.name, sum.Reserved/n/(1<<20), least/(1<<20), most/(1<<20),
			sum.Used/n/(1<<20), float64(sum.Shrinks)/n, sum.Faulted/n/(1<<30), float64(sum.OverLimit)/n)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if d.observed > 0 {
		fmt.Fprintf(out, "\nObserved in reality: %.0f MiB reserved on average.\n", d.observed/(1<<20))
	}
	_, err := fmt.Fprint(out, "\nOVER LIMIT counts moments when the service needed more than its limit, which in reality is an OOM kill.\n"+
		"How far the model is from a real cluster: docs/simulation.md.\n")
	return err
}

// scaleUp multiplies what is needed beyond the lowest point of the trace.
func scaleUp(t sim.Trace, by float64) {
	low := t[0].Need
	for _, p := range t {
		low = min(low, p.Need)
	}
	for i := range t {
		t[i].Need = low + int64(float64(t[i].Need-low)*by)
	}
}

func fromFile(path string) (demand, error) {
	f, err := os.Open(path)
	if err != nil {
		return demand{}, err
	}
	defer func() { _ = f.Close() }()
	t, err := parseTrace(f)
	return demand{traces: []sim.Trace{t}, source: "trace " + path}, err
}

// parseTrace reads lines of seconds,MiB. A first line that is not numbers is a header.
func parseTrace(r io.Reader) (sim.Trace, error) {
	var t sim.Trace
	lines := bufio.NewScanner(r)
	for n := 1; lines.Scan(); n++ {
		text := strings.TrimSpace(lines.Text())
		if text == "" {
			continue
		}
		a, b, ok := strings.Cut(text, ",")
		at, err1 := strconv.ParseFloat(strings.TrimSpace(a), 64)
		need, err2 := strconv.ParseFloat(strings.TrimSpace(b), 64)
		if !ok || err1 != nil || err2 != nil {
			if n == 1 {
				continue
			}
			return nil, fmt.Errorf("line %d: want seconds,MiB, got %q", n, text)
		}
		if !(at >= 0 && at <= 366*24*3600) || !(need >= 0 && need < 1<<30) {
			return nil, fmt.Errorf("line %d: out of range: %q", n, text)
		}
		t = append(t, sim.Point{At: time.Duration(at * float64(time.Second)), Need: int64(need * (1 << 20))})
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	return checkTrace(t)
}

// checkTrace moves the start to zero and refuses what cannot be replayed.
func checkTrace(t sim.Trace) (sim.Trace, error) {
	if len(t) < 2 {
		return nil, errors.New("the trace needs at least two points")
	}
	start := t[0].At
	for i := range t {
		if t[i].At -= start; i > 0 && t[i].At <= t[i-1].At {
			return nil, fmt.Errorf("the times of the trace must increase: point %d does not", i+1)
		}
	}
	if t.Duration() > 31*24*time.Hour {
		return nil, errors.New("the trace is longer than 31 days")
	}
	return t, nil
}

// fromPrometheus reads what the operator recorded about a pod.
func fromPrometheus(ctx context.Context, server, namespace, pod string, now time.Time, last time.Duration) (demand, error) {
	base, err := url.Parse(server)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return demand{}, fmt.Errorf("%q is not an http or https address", server)
	}
	if pod == "" {
		return demand{}, errors.New("-prometheus needs -pod")
	}
	const most = 10000 // Prometheus refuses more than 11000 points
	step := max(time.Second, (last/most).Round(time.Second)+time.Second)
	read := func(metric string) (sim.Trace, error) {
		u := base.JoinPath("api/v1/query_range")
		u.RawQuery = url.Values{
			"query": {fmt.Sprintf("max(%s{namespace=%q,pod=%q})", metric, namespace, pod)},
			"start": {strconv.FormatInt(now.Add(-last).Unix(), 10)}, "end": {strconv.FormatInt(now.Unix(), 10)},
			"step": {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)}}.Encode()
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		var answer struct {
			Error string `json:"error"`
			Data  struct {
				Result []struct {
					Values [][2]any `json:"values"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&answer); err != nil {
			return nil, fmt.Errorf("prometheus answered %s: %w", resp.Status, err)
		}
		if answer.Error != "" {
			return nil, fmt.Errorf("prometheus: %s", answer.Error)
		}
		if len(answer.Data.Result) == 0 {
			return nil, fmt.Errorf("prometheus has no %s for pod %s/%s", metric, namespace, pod)
		}
		var t sim.Trace
		for _, v := range answer.Data.Result[0].Values {
			at, ok := v[0].(float64)
			text, _ := v[1].(string)
			value, err := strconv.ParseFloat(text, 64)
			if !ok || err != nil || !(value >= 0 && value < 1<<50) {
				return nil, fmt.Errorf("prometheus returned an unusable point: %v", v)
			}
			t = append(t, sim.Point{At: time.Duration(at * float64(time.Second)), Need: int64(value)})
		}
		return checkTrace(t)
	}
	need, err := read("reclaim_container_needed_bytes")
	if err != nil {
		return demand{}, err
	}
	request, err := read("reclaim_container_request_bytes")
	if err != nil {
		return demand{}, err
	}
	sum := 0.0
	for i := 1; i < len(request); i++ {
		sum += float64(request[i-1].Need) * (request[i].At - request[i-1].At).Seconds()
	}
	return demand{traces: []sim.Trace{need}, observed: sum / request.Duration().Seconds(),
		source: fmt.Sprintf("what %s/%s needed, as Prometheus scraped it (bursts between scrapes are missing)", namespace, pod)}, nil
}
