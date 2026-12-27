package guard

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBreakerOpensBacksOffAndRecovers(t *testing.T) {
	value, fail := 0.01, error(nil)
	g := &Guard{Max: 0.05, Query: func(context.Context, string) (float64, error) { return value, fail }}
	now := time.Unix(1000, 0)
	want := func(s State, what string) {
		t.Helper()
		if got, why := g.Check(now); got != s {
			t.Fatalf("%s: state %s (%s), want %s", what, got, why, s)
		}
	}
	want(Closed, "objective met")
	value = 0.2
	want(Closed, "not asked again within the interval")
	now = now.Add(CheckEvery)
	want(Closed, "one miss may be a mistake")
	now = now.Add(CheckEvery)
	want(Open, "objective missed twice")
	value = 0.01
	now = now.Add(holdFirst - time.Second)
	want(Open, "one good reading does not close it")
	now = now.Add(2 * time.Second)
	want(Closed, "after the wait")
	value = 0.2
	now = now.Add(time.Minute)
	want(Closed, "first new miss")
	now = now.Add(CheckEvery)
	want(Open, "missed again soon")
	until, hold := g.Hold()
	g = &Guard{Max: g.Max, Query: g.Query}
	g.Resume(until, hold)
	want(Open, "after a restart of the operator")
	value = 0.01
	now = now.Add(holdFirst + time.Minute)
	want(Open, "the second wait is longer")
	now = now.Add(holdFirst)
	want(Closed, "after the second wait")
	now = now.Add(time.Hour)
	value = 0.2
	want(Closed, "first miss after a long time")
	now = now.Add(CheckEvery)
	want(Open, "missed after a long time")
	value = 0.01
	now = now.Add(holdFirst + time.Second)
	want(Closed, "the wait starts over")
	fail = errors.New("down")
	now = now.Add(CheckEvery)
	want(Blind, "no answer")
	fail, value = nil, math.NaN()
	now = now.Add(CheckEvery)
	want(Closed, "no traffic")
}

func TestASlowAnswerIsNotWaitedFor(t *testing.T) {
	release := make(chan struct{})
	asked := 0
	g := &Guard{Max: 1, Expression: "old", Query: func(context.Context, string) (float64, error) { asked++; <-release; return 0, errors.New("late") }}
	now, start := time.Unix(1000, 0), time.Now()
	for range 3 {
		if s, _ := g.Check(now); s != Closed {
			t.Fatal("decided without an answer")
		}
		now = now.Add(CheckEvery)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("waited %s", took)
	}
	g.Expression = "new"
	close(release)
	if s, _ := g.Check(now); s != Closed {
		t.Error("used the answer to an earlier question")
	}
	if s, why := g.Check(now); s != Blind || strings.Contains(why, "late") {
		t.Errorf("%s: %s", s, why)
	}
	if asked != 2 {
		t.Errorf("asked %d times", asked)
	}
}

func TestPrometheusAnswers(t *testing.T) {
	body := ""
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/prom/api/v1/query" || r.URL.Query().Get("query") != `a{b="c"} > 1` {
			t.Errorf("asked for %s", r.URL)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer s.Close()
	q, err := Prometheus(s.URL + "/prom")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		body string
		want float64
		ok   bool
	}{
		{`{"status":"success","data":{"resultType":"scalar","result":[1,"0.25"]}}`, 0.25, true},
		{`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"3"]}]}}`, 3, true},
		{`{"status":"success","data":{"resultType":"vector","result":[]}}`, 0, false},
		{`{"status":"success","data":{"resultType":"vector","result":[{"value":[1,"3"]},{"value":[1,"4"]}]}}`, 0, false},
		{`{"status":"success","data":{"resultType":"matrix","result":[]}}`, 0, false},
		{`{"status":"error","error":"bad query"}`, 0, false},
		{`<html>`, 0, false},
	} {
		body = c.body
		if got, err := q(context.Background(), `a{b="c"} > 1`); got != c.want || (err == nil) != c.ok {
			t.Errorf("%s: got %v, %v", c.body, got, err)
		}
	}
	for _, bad := range []string{"", "prometheus:9090", "file:///etc/passwd", "http://"} {
		if _, err := Prometheus(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
