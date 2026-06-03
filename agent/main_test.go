package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// brainAgainstProm builds a Brain whose Prometheus client points at the given
// handler. Loki and the backend are unused on the paths these tests drive
// (the handler returns an empty alert list, so diagnoseAlert never runs).
func brainAgainstProm(t *testing.T, handler http.HandlerFunc) *Brain {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	path := filepath.Join(t.TempDir(), "incidents.json")
	cfg := &Config{IncidentsPath: path, HTTPTimeout: time.Second}
	return newBrain(
		cfg,
		newPrometheusClient(srv.URL, time.Second),
		newLokiClient("http://example.invalid", time.Second),
		&fakeOKBackend{},
		&recordingEscalator{},
	)
}

// TestTickWithTimeoutBoundsAHangingTick asserts that tickWithTimeout bounds the
// tick at roughly timeout*2 (main.go:81): a backend that never responds must
// not stall the loop forever. We hang the Prometheus handler until its request
// context is cancelled, then measure how long the tick took to give up.
func TestTickWithTimeoutBoundsAHangingTick(t *testing.T) {
	t.Parallel()

	const timeout = 100 * time.Millisecond

	handler := func(w http.ResponseWriter, r *http.Request) {
		// Block until the client's per-tick deadline cancels this request.
		<-r.Context().Done()
	}
	brain := brainAgainstProm(t, handler)

	start := time.Now()
	tickWithTimeout(context.Background(), brain, timeout)
	elapsed := time.Since(start)

	// Doubled deadline = ~200ms. Lower bound (>150ms) rejects the un-doubled
	// (~100ms) case; upper bound (<800ms) rejects an unbounded tick while
	// leaving generous slack for slow CI.
	if elapsed < 150*time.Millisecond {
		t.Errorf("tick returned in %v, sooner than timeout*2 (~%v) — deadline not doubled?", elapsed, 2*timeout)
	}
	if elapsed > 800*time.Millisecond {
		t.Errorf("tick took %v — the per-tick deadline did not bound a hanging backend", elapsed)
	}
}

// TestTickWithTimeoutHonorsCancelledParent asserts that a parent cancellation
// propagates into the tick: when the root context is already cancelled (the
// SIGINT/SIGTERM path in main), the tick returns promptly without panicking
// and writes nothing.
func TestTickWithTimeoutHonorsCancelledParent(t *testing.T) {
	t.Parallel()

	reached := false
	handler := func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"alerts":[]}}`))
	}
	brain := brainAgainstProm(t, handler)

	parent, cancel := context.WithCancel(context.Background())
	cancel() // simulate shutdown signal already received

	done := make(chan struct{})
	go func() {
		tickWithTimeout(parent, brain, time.Second)
		close(done)
	}()

	select {
	case <-done:
		// Returned promptly — the cancellation short-circuited the tick.
	case <-time.After(2 * time.Second):
		t.Fatalf("tickWithTimeout did not return after parent cancellation")
	}

	if reached {
		t.Errorf("prometheus was contacted despite a cancelled parent context")
	}
}

// TestShutdownLoopExitsOnCancel documents and pins the run-loop contract from
// main(): a select over ctx.Done() and ticker.C must exit promptly when the
// root context is cancelled (the SIGINT/SIGTERM handler calls cancel()).
// main() itself is not invoked here (it blocks and calls log.Fatalf), but the
// loop's cancellation semantics are load-bearing for clean `docker stop`.
func TestShutdownLoopExitsOnCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	ticker := time.NewTicker(time.Hour) // long enough to never fire in this test
	defer ticker.Stop()

	exited := make(chan struct{})
	go func() {
		for {
			select {
			case <-ctx.Done():
				close(exited)
				return
			case <-ticker.C:
			}
		}
	}()

	cancel()

	select {
	case <-exited:
		// Loop observed cancellation and returned.
	case <-time.After(time.Second):
		t.Fatalf("shutdown loop did not exit after context cancellation")
	}
}
