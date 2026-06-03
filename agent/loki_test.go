package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestFetchRecentLogs exercises the Loki query_range parsing paths against
// httptest fixtures carrying the real streams envelope. Mirrors the shape of
// prometheus_test.go so the two HTTP clients stay tested the same way.
func TestFetchRecentLogs(t *testing.T) {
	t.Parallel()

	// Two values, intentionally oldest-first in the wire payload so we can
	// assert fetchRecentLogs re-sorts newest-first.
	const twoLines = `{
		"status": "success",
		"data": {
			"resultType": "streams",
			"result": [
				{
					"stream": {"container": "aceso", "job": "docker"},
					"values": [
						["1700000001000000000", "older line"],
						["1700000002000000000", "newer line"]
					]
				}
			]
		}
	}`

	const emptyStreams = `{
		"status": "success",
		"data": {"resultType": "streams", "result": []}
	}`

	const matrixResult = `{
		"status": "success",
		"data": {"resultType": "matrix", "result": []}
	}`

	const apiNotSuccess = `{
		"status": "error",
		"data": {"resultType": "streams", "result": []}
	}`

	tests := []struct {
		name          string
		status        int
		body          string
		wantErr       bool
		wantErrSubstr string
		wantCount     int
		assertLines   func(t *testing.T, lines []LogLine)
	}{
		{
			name:      "two lines are parsed and sorted newest-first",
			status:    http.StatusOK,
			body:      twoLines,
			wantCount: 2,
			assertLines: func(t *testing.T, lines []LogLine) {
				t.Helper()
				if lines[0].Line != "newer line" {
					t.Errorf("lines[0].Line = %q, want newest %q", lines[0].Line, "newer line")
				}
				if lines[1].Line != "older line" {
					t.Errorf("lines[1].Line = %q, want oldest %q", lines[1].Line, "older line")
				}
				if !lines[0].Timestamp.After(lines[1].Timestamp) {
					t.Errorf("expected lines[0] newer than lines[1]; got %v then %v",
						lines[0].Timestamp, lines[1].Timestamp)
				}
				if lines[0].Stream["container"] != "aceso" {
					t.Errorf("stream label container = %q, want %q", lines[0].Stream["container"], "aceso")
				}
			},
		},
		{
			name:      "empty streams returns empty slice without panic",
			status:    http.StatusOK,
			body:      emptyStreams,
			wantCount: 0,
		},
		{
			name:          "non-2xx status is propagated as error",
			status:        http.StatusInternalServerError,
			body:          `boom`,
			wantErr:       true,
			wantErrSubstr: "unexpected status 500",
		},
		{
			name:          "malformed json is propagated as error",
			status:        http.StatusOK,
			body:          `{not json`,
			wantErr:       true,
			wantErrSubstr: "decoding json",
		},
		{
			name:          "api status not success is propagated",
			status:        http.StatusOK,
			body:          apiNotSuccess,
			wantErr:       true,
			wantErrSubstr: "api status",
		},
		{
			name:          "non-streams resultType is rejected",
			status:        http.StatusOK,
			body:          matrixResult,
			wantErr:       true,
			wantErrSubstr: "unsupported resultType",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var gotPath, gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotQuery = r.URL.RawQuery
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)

			client := newLokiClient(srv.URL, 2*time.Second)
			alert := Alert{Labels: map[string]string{"instance": "vps01"}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			lines, err := client.fetchRecentLogs(ctx, alert, 10*time.Minute, 50)

			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Errorf("err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if gotPath != "/loki/api/v1/query_range" {
				t.Errorf("hit path = %q, want %q", gotPath, "/loki/api/v1/query_range")
			}
			if !strings.Contains(gotQuery, "direction=backward") {
				t.Errorf("query = %q, want it to set direction=backward", gotQuery)
			}
			if !strings.Contains(gotQuery, "limit=50") {
				t.Errorf("query = %q, want it to set limit=50", gotQuery)
			}
			if len(lines) != tc.wantCount {
				t.Fatalf("len(lines) = %d, want %d (lines=%+v)", len(lines), tc.wantCount, lines)
			}
			if tc.assertLines != nil {
				tc.assertLines(t, lines)
			}
		})
	}
}

// TestFetchRecentLogsEmptySelectorShortCircuits verifies that an alert whose
// labels yield no preferred key never hits the network — Aceso must refuse to
// scrape the whole cluster's logs (loki.go:57-60).
func TestFetchRecentLogsEmptySelectorShortCircuits(t *testing.T) {
	t.Parallel()

	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hit = true
	}))
	t.Cleanup(srv.Close)

	client := newLokiClient(srv.URL, 2*time.Second)
	// No preferred label (job/instance/container/...) present.
	alert := Alert{Labels: map[string]string{"alertname": "Whatever", "severity": "warning"}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	lines, err := client.fetchRecentLogs(ctx, alert, 10*time.Minute, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if lines != nil {
		t.Errorf("lines = %+v, want nil for empty selector", lines)
	}
	if hit {
		t.Errorf("server was contacted; expected short-circuit before any request")
	}
}

// TestFetchRecentLogsRequestFails covers the transport-error path: the server
// is closed before the request fires, so the dial fails and the error is
// wrapped with the loki: prefix.
func TestFetchRecentLogsRequestFails(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close() // immediately, so the dial fails

	client := newLokiClient(srv.URL, 500*time.Millisecond)
	alert := Alert{Labels: map[string]string{"instance": "vps01"}}
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	_, err := client.fetchRecentLogs(ctx, alert, 10*time.Minute, 50)
	if err == nil {
		t.Fatalf("expected error from closed server, got nil")
	}
	if !strings.Contains(err.Error(), "loki:") {
		t.Errorf("err = %q, want it to be wrapped with loki: prefix", err.Error())
	}
}

// TestBuildLogQL covers the pure label-selector builder, including the
// preferred-key priority order and the empty-result guard.
func TestBuildLogQL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{
			name:   "single preferred label",
			labels: map[string]string{"instance": "vps01"},
			want:   `{instance="vps01"}`,
		},
		{
			name: "multiple labels emit in preferred priority order",
			// job before instance before container, regardless of map order.
			labels: map[string]string{"container": "aceso", "instance": "vps01", "job": "docker"},
			want:   `{job="docker",instance="vps01",container="aceso"}`,
		},
		{
			name:   "no preferred labels yields empty string",
			labels: map[string]string{"alertname": "HighCPU", "severity": "warning"},
			want:   "",
		},
		{
			name:   "empty-string label value is skipped",
			labels: map[string]string{"instance": "", "job": "docker"},
			want:   `{job="docker"}`,
		},
		{
			name:   "nil labels yields empty string",
			labels: nil,
			want:   "",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := buildLogQL(tc.labels); got != tc.want {
				t.Errorf("buildLogQL(%v) = %q, want %q", tc.labels, got, tc.want)
			}
		})
	}
}
