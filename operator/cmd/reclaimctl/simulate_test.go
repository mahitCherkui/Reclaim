package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSimulatePatternAndFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.csv")
	if err := os.WriteFile(path, []byte("seconds,MiB\n100,64\n700,400\n710,64\n1900,64\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-pattern", "periodic", "-length", "1h", "-seeds", "2"}, {"-trace", path}} {
		var a, b strings.Builder
		if err := simulate(context.Background(), args, &a); err != nil {
			t.Fatal(args, err)
		}
		if err := simulate(context.Background(), args, &b); err != nil || a.String() != b.String() {
			t.Errorf("%v is not repeatable", args)
		}
		for _, want := range []string{"Modeled, not measured", "no Reclaim, fast decay", "Reactive", "Learned", "768 MiB"} {
			if !strings.Contains(a.String(), want) {
				t.Errorf("%v: missing %q in\n%s", args, want, a.String())
			}
		}
	}
}

func TestSimulateRejects(t *testing.T) {
	for _, args := range [][]string{{"-pattern", "nope"}, {"-max", "64Mi"}, {"-scale", "0"}, {"-window", "0s"}, {"-grow-at", "0"},
		{"-length", "9999h"}, {"-trace", "/does/not/exist"}, {"-prometheus", "ftp://x", "-pod", "a"}, {"-prometheus", "http://x"}, {"extra"}} {
		if err := simulate(context.Background(), args, &strings.Builder{}); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	for _, text := range []string{"", "1,2\n", "1,2\n1,3\n", "1,2\n2,x\n", "1,2\n2,NaN\n", "1,2\n2,-1\n", "0,1\n1e300,1\n"} {
		if _, err := parseTrace(strings.NewReader(text)); err == nil {
			t.Errorf("trace %q was accepted", text)
		}
	}
}

func TestScaleKeepsTheLowestPoint(t *testing.T) {
	trace, err := parseTrace(strings.NewReader("0,100\n1,300\n2,100\n"))
	if err != nil {
		t.Fatal(err)
	}
	scaleUp(trace, 2)
	if trace[0].Need>>20 != 100 || trace[1].Need>>20 != 500 {
		t.Errorf("%+v", trace)
	}
}

func TestSimulateFromPrometheus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v, q := 64<<20, r.URL.Query().Get("query")
		if strings.Contains(q, "request") {
			v = 256 << 20
		}
		if !strings.Contains(q, `namespace="shop",pod="web-0"`) {
			fmt.Fprint(w, `{"data":{"result":[]}}`)
			return
		}
		fmt.Fprintf(w, `{"data":{"result":[{"values":[[1000,"%d"],[1600,"%d"]]}]}}`, v, v)
	}))
	defer server.Close()
	d, err := fromPrometheus(context.Background(), server.URL, "shop", "web-0", time.Unix(2000, 0), time.Hour)
	if err != nil || d.observed != 256<<20 || d.traces[0].Duration() != 10*time.Minute {
		t.Errorf("%+v, %v", d, err)
	}
	if _, err := fromPrometheus(context.Background(), server.URL, "shop", "other", time.Unix(2000, 0), time.Hour); err == nil {
		t.Error("an unknown pod must be an error")
	}
}
