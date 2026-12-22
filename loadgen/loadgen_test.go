package main

import (
	"reflect"
	"testing"
	"time"
)

func TestPercentileNearestRank(t *testing.T) {
	var s []time.Duration
	for i := 1; i <= 200; i++ {
		s = append(s, time.Duration(i))
	}
	for p, want := range map[float64]time.Duration{0: 1, 50: 100, 99: 198, 100: 200} {
		if got := Percentile(s, p); got != want {
			t.Errorf("p%v = %d, want %d", p, got, want)
		}
	}
	if Percentile(nil, 50) != 0 {
		t.Error("empty input should give 0")
	}
}

func TestScheduleIsRepeatableAndOrdered(t *testing.T) {
	for _, pattern := range []string{"sparse", "train", "random", "growing", "idle", "surge", "fragment", "steady"} {
		c := ScheduleConfig{Pattern: pattern, Duration: 2 * time.Minute, BurstMB: 400, HoldMS: 500, Seed: 7, PurgeDelay: time.Second}
		a, err := BuildSchedule(c)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := BuildSchedule(c)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s: same seed gave different schedules", pattern)
		}
		for i := 1; i < len(a); i++ {
			if a[i].At < a[i-1].At {
				t.Errorf("%s: event %d is out of order", pattern, i)
			}
		}
	}
}

func TestTrainPurgesOncePerQuietPeriod(t *testing.T) {
	c := ScheduleConfig{Pattern: "train", Duration: time.Minute, BurstMB: 1, PurgeDelay: 3 * time.Second}
	events, _ := BuildSchedule(c)
	bursts, purges := 0, 0
	for _, e := range events {
		switch e.Kind {
		case "burst":
			bursts++
		case "purge":
			purges++
		}
	}
	if bursts != 15 || purges != 1 {
		t.Errorf("got %d bursts and %d purges, want 15 and 1", bursts, purges)
	}
}

func TestUnknownPattern(t *testing.T) {
	if _, err := BuildSchedule(ScheduleConfig{Pattern: "nope"}); err == nil {
		t.Error("want an error")
	}
}
