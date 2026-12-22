// loadgen sends repeatable traffic to burstd and records latency and memory.
//
// /work requests are open loop: they are sent on a fixed timetable and latency
// is measured from the scheduled time, so a stalled server is not hidden by a
// client that politely waits for it.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

type sample struct {
	AtMS  int64           `json:"at_ms"`
	Stats json.RawMessage `json:"stats"`
}

type result struct {
	Pattern   string         `json:"pattern"`
	Seed      int64          `json:"seed"`
	RateHz    int            `json:"rate_hz"`
	DurationS float64        `json:"duration_s"`
	BurstMB   int            `json:"burst_mb"`
	Work      LatencySummary `json:"work"`
	Burst     LatencySummary `json:"burst"`
	Purge     LatencySummary `json:"purge"`
	Errors    map[string]int `json:"errors"`
	Samples   []sample       `json:"samples"`
}

type recorder struct {
	mu        sync.Mutex
	latencies map[string][]time.Duration
	errors    map[string]int
	samples   []sample
	live      *histograms // for Prometheus; nil keeps every latency instead
}

func (r *recorder) add(kind string, d time.Duration, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.errors[kind]++
		return
	}
	if r.live != nil {
		r.live.observe(kind, d)
		return
	}
	r.latencies[kind] = append(r.latencies[kind], d)
}

func call(c *http.Client, method, url string) ([]byte, error) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s: %s", url, resp.Status)
	}
	return body, err
}

func main() {
	var cfg ScheduleConfig
	url := flag.String("url", "http://127.0.0.1:8080", "burstd base URL")
	rate := flag.Int("rate", 100, "/work requests per second")
	sampleEvery := flag.Duration("sample", 250*time.Millisecond, "how often to read /stats; 0 never does")
	metrics := flag.String("metrics", "", "serve Prometheus metrics here, for example :9100, instead of printing a summary")
	wait := flag.Duration("wait", 30*time.Second, "how long to wait for the server to answer")
	flag.StringVar(&cfg.Pattern, "pattern", "sparse", "sparse, train, random, growing, idle, surge, fragment or steady")
	flag.DurationVar(&cfg.Duration, "duration", time.Minute, "run length")
	flag.IntVar(&cfg.BurstMB, "burst-mb", 400, "burst size in MiB")
	flag.DurationVar(&cfg.Every, "every", 15*time.Second, "gap between bursts of the sparse pattern")
	flag.IntVar(&cfg.HoldMS, "hold-ms", 500, "how long each burst is held")
	flag.IntVar(&cfg.RampMS, "ramp-ms", 0, "how long each burst takes to build up")
	flag.Int64Var(&cfg.Seed, "seed", 1, "seed for the random pattern")
	flag.DurationVar(&cfg.PurgeDelay, "purge-delay", 0, "purge this long after each burst group; 0 never purges")
	flag.Parse()

	events, err := BuildSchedule(cfg)
	if err != nil {
		log.Fatal(err)
	}
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: 256},
	}
	// One stalled connection must not use up the whole wait.
	probe := &http.Client{Timeout: 2 * time.Second, Transport: client.Transport}
	for deadline := time.Now().Add(*wait); ; time.Sleep(50 * time.Millisecond) {
		if _, err := call(probe, http.MethodGet, *url+"/healthz"); err == nil {
			break
		} else if time.Now().After(deadline) {
			log.Fatalf("server not ready: %v", err)
		}
	}

	rec := &recorder{latencies: map[string][]time.Duration{}, errors: map[string]int{}}
	if *metrics != "" {
		rec.live = newHistograms()
		http.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			rec.live.write(w, rec.errors)
		})
		go func() { log.Fatal(http.ListenAndServe(*metrics, nil)) }()
	}
	var wg sync.WaitGroup
	start := time.Now()
	// fire runs one request at its scheduled time and records it under kind.
	fire := func(at time.Duration, kind, method, path string) {
		defer wg.Done()
		_, err := call(client, method, *url+path)
		rec.add(kind, time.Since(start)-at, err)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, e := range events {
			if e.At >= cfg.Duration {
				break
			}
			time.Sleep(e.At - time.Since(start))
			wg.Add(1)
			path := "/" + e.Kind
			if e.Kind != "purge" {
				path += fmt.Sprintf("?mb=%d&hold_ms=%d&ramp_ms=%d", e.MB, e.HoldMS, cfg.RampMS)
			}
			go fire(e.At, e.Kind, http.MethodPost, path)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for at := time.Duration(0); *sampleEvery > 0 && at <= cfg.Duration; at += *sampleEvery {
			time.Sleep(at - time.Since(start))
			body, err := call(client, http.MethodGet, *url+"/stats")
			if err != nil {
				rec.add("stats", 0, err)
				continue
			}
			rec.mu.Lock()
			rec.samples = append(rec.samples, sample{time.Since(start).Milliseconds(), body})
			rec.mu.Unlock()
		}
	}()
	if *rate > 0 {
		interval := time.Second / time.Duration(*rate)
		for at := time.Duration(0); at < cfg.Duration; at += interval {
			time.Sleep(at - time.Since(start))
			wg.Add(1)
			go fire(at, "work", http.MethodGet, "/work")
		}
	}
	wg.Wait()

	out := result{
		Pattern: cfg.Pattern, Seed: cfg.Seed, RateHz: *rate,
		DurationS: cfg.Duration.Seconds(), BurstMB: cfg.BurstMB,
		Work:   Summarize(rec.latencies["work"]),
		Burst:  Summarize(rec.latencies["burst"]),
		Purge:  Summarize(rec.latencies["purge"]),
		Errors: rec.errors, Samples: rec.samples,
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		log.Fatal(err)
	}
}
