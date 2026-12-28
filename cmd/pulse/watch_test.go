package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lux0ra/pulse/internal/agent"
)

func TestCmdWatchRealtimeLiveNoCacheAndUntil(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cache-Control") != "no-cache" {
			t.Errorf("expected Cache-Control: no-cache header, got %q", r.Header.Get("Cache-Control"))
		}
		n := hits.Add(1)
		state := "running"
		if n >= 3 {
			state = "ready"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache, no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tick":     n,
			"state":    state,
			"progress": n * 33,
		})
	}))
	defer srv.Close()

	// 1. Live 5-poll watch with --no-cache (zero disk cache, 5 fresh server hits)
	code := cmdWatch([]string{srv.URL, "-n", "5", "-i", "0ms", "--no-cache"})
	if code != agent.ExitOK {
		t.Fatalf("expected exit 0, got %d", code)
	}
	if got := hits.Load(); got != 5 {
		t.Fatalf("expected 5 live origin hits, got %d", got)
	}

	// 2. --until stops early once $.state == ready
	hits.Store(0)
	code = cmdWatch([]string{srv.URL, "-n", "10", "-i", "0ms", "--no-cache", "--until", "$.state=ready"})
	if code != agent.ExitOK {
		t.Fatalf("expected exit 0 on --until match, got %d", code)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("expected early stop at hit 3, got %d", got)
	}

	// 3. --until returns ExitAssert (5) when never matched
	hits.Store(0)
	code = cmdWatch([]string{srv.URL, "-n", "2", "-i", "0ms", "--no-cache", "--until", "$.state=ready"})
	if code != agent.ExitAssert {
		t.Fatalf("expected ExitAssert (5) when --until not matched, got %d", code)
	}
}
