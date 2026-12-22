package main

import (
	"fmt"
	"math/rand"
	"time"
)

// Event is one thing loadgen does to the server besides steady /work traffic.
type Event struct {
	At     time.Duration
	Kind   string // "burst", "purge", "live" or "fragment"
	MB     int
	HoldMS int
}

// ScheduleConfig describes a repeatable traffic pattern.
type ScheduleConfig struct {
	Pattern  string
	Duration time.Duration
	BurstMB  int
	HoldMS   int
	RampMS   int // how long each burst takes to build up
	Seed     int64
	Every    time.Duration // gap between sparse bursts
	// PurgeDelay adds a purge this long after a burst group ends. Zero adds none.
	PurgeDelay time.Duration
}

// BuildSchedule returns the events in time order. The same config always gives
// the same schedule.
func BuildSchedule(c ScheduleConfig) ([]Event, error) {
	var events []Event
	hold := time.Duration(c.HoldMS) * time.Millisecond
	// group adds bursts at the given times, then a purge once they are over.
	group := func(mb int, times ...time.Duration) {
		for _, t := range times {
			events = append(events, Event{At: t, Kind: "burst", MB: mb, HoldMS: c.HoldMS})
		}
		if c.PurgeDelay > 0 {
			events = append(events, Event{At: times[len(times)-1] + hold + c.PurgeDelay, Kind: "purge"})
		}
	}
	if c.Every <= 0 {
		c.Every = 15 * time.Second
	}
	switch c.Pattern {
	case "sparse": // One burst at a fixed interval.
		for t := time.Second; t < c.Duration; t += c.Every {
			group(c.BurstMB, t)
		}
	case "train": // A burst every 2 s for half of each minute, then quiet.
		for start := time.Second; start < c.Duration; start += time.Minute {
			var times []time.Duration
			for t := start; t < start+30*time.Second && t < c.Duration; t += 2 * time.Second {
				times = append(times, t)
			}
			group(c.BurstMB, times...)
		}
	case "random": // Exponential gaps (mean 20 s), sizes from half to all of BurstMB.
		rng := rand.New(rand.NewSource(c.Seed))
		for t := time.Second; t < c.Duration; {
			group(c.BurstMB/2+rng.Intn(c.BurstMB/2+1), t)
			gap := time.Duration(rng.ExpFloat64() * float64(20*time.Second))
			t += hold + 2*time.Second + gap
		}
	case "growing": // Live memory climbs in ten steps with small bursts on top.
		const steps = 10
		for i := range steps {
			at := time.Second + time.Duration(i)*c.Duration/steps
			events = append(events, Event{At: at, Kind: "live", MB: c.BurstMB * (i + 1) / steps})
			group(c.BurstMB/4, at+c.Duration/(2*steps))
		}
	case "idle": // Busy for a moment, then quiet to the end.
		group(c.BurstMB, time.Second, time.Second+hold+2*time.Second)
	case "surge": // Quiet long enough to be shrunk, then the largest burst with no warning.
		for t := time.Second; t < c.Duration; t += 45 * time.Second {
			group(c.BurstMB/4, t)
			group(c.BurstMB, t+40*time.Second)
		}
	case "fragment": // Each round leaves a quarter of its small objects behind, in scattered pages.
		for t := time.Second; t < c.Duration; t += 60 * time.Second {
			events = append(events, Event{At: t, Kind: "fragment", MB: c.BurstMB / 2})
			group(c.BurstMB, t+5*time.Second)
		}
	case "steady": // No bursts.
	default:
		return nil, fmt.Errorf("unknown pattern %q", c.Pattern)
	}
	return events, nil
}
