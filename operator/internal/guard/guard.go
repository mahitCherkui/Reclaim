// Package guard stops a policy from saving memory while a service misses its objective.
//
// It is a circuit breaker, not a controller that tunes a size until latency is just acceptable.
// Latency is too noisy for that: two identical services in this project's own benchmark differed by
// 21% at p99. An absolute objective that is clearly missed is a signal; a few percent are not.
package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	// CheckEvery is how often the objective is evaluated.
	CheckEvery   = 15 * time.Second
	timeout      = 5 * time.Second
	patience     = 100 * time.Millisecond // of one Check
	missesToOpen = 2
	holdFirst    = 5 * time.Minute
	holdMost     = 2 * time.Hour
	maxAnswer    = 1 << 20
)

// Query returns the current value of an expression.
type Query func(ctx context.Context, expression string) (float64, error)

// Prometheus queries the server at address.
func Prometheus(address string) (Query, error) {
	base, err := url.Parse(address)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("%q is not an http or https address", address)
	}
	// Following a redirect could lead the operator somewhere its administrator did not choose.
	c := &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, expression string) (float64, error) {
		u := base.JoinPath("api/v1/query")
		u.RawQuery = url.Values{"query": {expression}}.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return 0, err
		}
		resp, err := c.Do(req)
		if err != nil {
			return 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		var answer struct {
			Status string `json:"status"`
			Error  string `json:"error"`
			Data   struct {
				Type   string          `json:"resultType"`
				Result json.RawMessage `json:"result"`
			} `json:"data"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&answer); err != nil {
			return 0, fmt.Errorf("prometheus answered %s: %w", resp.Status, err)
		}
		if answer.Status != "success" {
			return 0, fmt.Errorf("prometheus: %s", answer.Error)
		}
		return value(answer.Data.Type, answer.Data.Result)
	}, nil
}

// value accepts a scalar or a vector with exactly one element: with several, or none, it is not clear
// which one the objective is about.
func value(kind string, result json.RawMessage) (float64, error) {
	var point [2]any
	switch kind {
	case "scalar":
		if err := json.Unmarshal(result, &point); err != nil {
			return 0, err
		}
	case "vector":
		var series []struct {
			Value [2]any `json:"value"`
		}
		if err := json.Unmarshal(result, &series); err != nil {
			return 0, err
		}
		if len(series) != 1 {
			return 0, fmt.Errorf("the query returned %d series, want exactly 1", len(series))
		}
		point = series[0].Value
	default:
		return 0, fmt.Errorf("the query returned a %s, want one number", kind)
	}
	text, _ := point[1].(string)
	return strconv.ParseFloat(text, 64)
}

// Guard is the breaker of one policy. It is not safe for concurrent use.
type Guard struct {
	Query      Query
	Expression string
	Max        float64

	checkedAt time.Time
	openUntil time.Time
	hold      time.Duration
	misses    int // in a row
	err       error
	pending   chan answer
}

type answer struct {
	expression string
	value      float64
	err        error
}

// State is what the breaker allows.
type State string

// The states.
const (
	Closed State = "Closed" // the objective is met: carry on
	Blind  State = "Blind"  // the objective cannot be read: change nothing
	Open   State = "Open"   // it was missed: give memory back and wait
)

// States lists every state, for metrics.
var States = []State{Closed, Blind, Open}

// Resume restores what Hold returned to an earlier operator.
func (g *Guard) Resume(until time.Time, hold time.Duration) { g.openUntil, g.hold = until, hold }

// Hold returns what must survive a restart: until when nothing shrinks, and how long that wait was.
func (g *Guard) Hold() (until time.Time, hold time.Duration) { return g.openUntil, g.hold }

// Check evaluates the objective if that is due, and reports whether shrinking is allowed. A slow
// answer is not waited for: a later call picks it up.
//
// It takes two misses in a row, because one can be a scrape that went wrong. Every further one soon
// after the last doubles the wait, so a service that cannot meet its objective with less memory is
// not tried again and again.
//
// The reasons it gives reach whoever may read the policy, so they never repeat a value or an error
// from Prometheus. Err has the details.
func (g *Guard) Check(now time.Time) (State, string) {
	if g.pending == nil && (g.checkedAt.IsZero() || now.Sub(g.checkedAt) >= CheckEvery) {
		g.checkedAt, g.pending = now, make(chan answer, 1)
		go func(out chan<- answer, query Query, expression string) {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			v, err := query(ctx, expression)
			out <- answer{expression, v, err}
		}(g.pending, g.Query, g.Expression)
	}
	if g.pending != nil {
		select {
		case a := <-g.pending:
			g.pending = nil
			g.take(a, now)
		case <-time.After(patience):
		}
	}
	switch {
	case now.Before(g.openUntil):
		return Open, "the objective was missed; no shrinks until " + g.openUntil.UTC().Format(time.TimeOnly) + " UTC"
	case g.err != nil:
		return Blind, "the objective cannot be read; see the operator's log"
	}
	return Closed, ""
}

// Err is why the last evaluation failed, for the operator's log.
func (g *Guard) Err() error { return g.err }

func (g *Guard) take(a answer, now time.Time) {
	if a.expression != g.Expression {
		return // It answers a question the policy no longer asks.
	}
	g.err = a.err
	// NaN is a quantile without traffic. Nobody waits then, so nothing is missed.
	if a.err != nil || !(a.value > g.Max) {
		g.misses = 0
		return
	}
	if g.misses++; g.misses < missesToOpen {
		return
	}
	switch {
	case now.Before(g.openUntil): // Still the same miss.
	case g.hold > 0 && now.Sub(g.openUntil) < 2*g.hold:
		g.hold = min(2*g.hold, holdMost)
	default:
		g.hold = holdFirst
	}
	g.openUntil = now.Add(g.hold)
}
