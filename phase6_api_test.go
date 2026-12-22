package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
)

type countedReads struct{ count atomic.Int64 }

func (c *countedReads) RoundTrip(r *http.Request) (*http.Response, error) {
	c.count.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

func TestPhase6LiveAPI(t *testing.T) {
	if os.Getenv("CAUSALATCH_PERF") != "1" {
		t.Skip("opt in with isolated performance Compose stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	transport := new(countedReads)
	client := &http.Client{Timeout: 10 * time.Second}
	ch := telemetry.Reader{ClickHouse: telemetry.ClickHouse{URL: perfClickHouse, User: "default", Client: &http.Client{Transport: transport, Timeout: 5 * time.Second}}}
	sizes := []int{1000, 10000}
	if os.Getenv("CAUSALATCH_PERF_SMOKE") == "1" {
		sizes = sizes[:1]
	}
	for _, size := range sizes {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "api.db")
			db, err := openStore(path)
			if err != nil {
				t.Fatal(err)
			}
			run, err := newRunID()
			if err == nil {
				err = runIncident(ctx, db, run, time.Minute, instantClock())
			}
			closeErr := db.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			traceID, err := hex.DecodeString(run)
			if err != nil {
				t.Fatal(err)
			}
			perfIngest(t, ctx, client, traceID, size)
			server := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}, Telemetry: ch}.Handler())
			defer server.Close()
			root := server.URL + "/api/v1/incidents"
			for _, view := range []string{"list", "detail", "poll", "summary", "graph", "timeline", "evidence", "explanation"} {
				t.Run(view, func(t *testing.T) {
					endpoint := root + "/" + run + "/" + view
					var validator string
					wantStatus := http.StatusOK
					switch view {
					case "list":
						endpoint = root
					case "detail":
						endpoint = root + "/" + run
					case "poll":
						endpoint = root + "/" + run
						validator, _ = requestAPI(t, ctx, client, endpoint, "", http.StatusOK)
						if validator == "" {
							t.Fatal("validator missing")
						}
						wantStatus = http.StatusNotModified
					}
					before := transport.count.Load()
					const requests = 30
					samples := make([]time.Duration, 0, requests)
					var bodyBytes int64
					for range requests {
						start := time.Now()
						_, bodyBytes = requestAPI(t, ctx, client, endpoint, validator, wantStatus)
						samples = append(samples, time.Since(start))
					}
					var elapsed time.Duration
					for _, duration := range samples {
						elapsed += duration
					}
					t.Logf("rows=%d endpoint=%s p50_ms=%.2f p95_ms=%.2f p99_ms=%.2f requests_per_second=%.2f bytes=%d clickhouse_queries=%d/%d",
						size, view, milliseconds(percentile(samples, 50)), milliseconds(percentile(samples, 95)), milliseconds(percentile(samples, 99)), requests/elapsed.Seconds(), bodyBytes, transport.count.Load()-before, requests)
				})
			}
		})
	}
}

func requestAPI(t *testing.T, ctx context.Context, client *http.Client, endpoint, validator string, wantStatus int) (string, int64) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	if validator != "" {
		req.Header.Set("If-None-Match", validator)
	}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	bytes, err := io.Copy(io.Discard, response.Body)
	if err != nil || response.StatusCode != wantStatus {
		t.Fatalf("%s returned %d, body read %v", endpoint, response.StatusCode, err)
	}
	return response.Header.Get("ETag"), bytes
}
