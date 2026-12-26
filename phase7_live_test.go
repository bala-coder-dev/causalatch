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
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
)

type measuredTransport struct{ queries, bytes atomic.Int64 }

type measuredBody struct {
	io.ReadCloser
	bytes *atomic.Int64
}

func (b measuredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes.Add(int64(n))
	return n, err
}

func (m *measuredTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	m.queries.Add(1)
	response, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		response.Body = measuredBody{response.Body, &m.bytes}
	}
	return response, err
}

func TestPhase7LivePolling(t *testing.T) {
	if os.Getenv("CAUSALATCH_PERF") != "1" {
		t.Skip("opt in with isolated performance Compose stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	client := &http.Client{Timeout: 10 * time.Second}
	transport := new(measuredTransport)
	reader := telemetry.Reader{ClickHouse: telemetry.ClickHouse{URL: perfClickHouse, User: "default", Client: &http.Client{Transport: transport, Timeout: 5 * time.Second}}}
	sizes := []int{10000, 20000}
	if os.Getenv("CAUSALATCH_PERF_SMOKE") == "1" {
		sizes = []int{1000}
	}
	for _, size := range sizes {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			if qualificationMode() {
				defer collectLoadResources(t)()
			}
			// Both binaries read exactly the same persisted rows. Use only the perf volume.
			run := fmt.Sprintf("7a7d%028x", size)
			count := perfNumber(t, ctx, client, "SELECT count() FROM causalatch.spans FINAL WHERE trace_id={id:String}", run)
			if count == 0 {
				id, err := hex.DecodeString(run)
				if err != nil {
					t.Fatal(err)
				}
				perfIngest(t, ctx, client, id, size)
			} else if count != int64(size) {
				t.Fatalf("fixture has %d rows, expected %d", count, size)
			}
			path := filepath.Join(t.TempDir(), "poll.db")
			db, err := openStore(path)
			if err != nil {
				t.Fatal(err)
			}
			err = runIncident(ctx, db, run, time.Minute, instantClock())
			if closeErr := db.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			server := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}, Telemetry: reader}.Handler())
			defer server.Close()
			endpoint := server.URL + "/api/v1/incidents/" + run
			etag, length := requestAPI(t, ctx, client, endpoint, "", http.StatusOK)
			if etag == "" || length == 0 {
				t.Fatal("missing full investigation or its validator")
			}
			t.Logf("body_bytes=%d etag=%s", length, etag)
			for _, parallel := range []int{1, 4} {
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				started := time.Now()
				queries, bytes := transport.queries.Load(), transport.bytes.Load()
				samples, peak := measurePolls(t, ctx, client, endpoint, etag, parallel)
				elapsed := time.Since(started)
				runtime.ReadMemStats(&after)
				n := uint64(len(samples))
				t.Logf("parallel=%d requests=%d p50_ms=%.2f p95_ms=%.2f p99_ms=%.2f req_per_s=%.2f queries=%d evidence_bytes_per_request=%d alloc_bytes_per_request=%d allocations_per_request=%d sampled_heap_bytes=%d",
					parallel, n, milliseconds(percentile(samples, 50)), milliseconds(percentile(samples, 95)), milliseconds(percentile(samples, 99)), float64(n)/elapsed.Seconds(), transport.queries.Load()-queries, (transport.bytes.Load()-bytes)/int64(n), (after.TotalAlloc-before.TotalAlloc)/n, (after.Mallocs-before.Mallocs)/n, peak)
			}
		})
	}
}

func TestPhase7LiveValidatorWithDuplicateAndReplacement(t *testing.T) {
	if os.Getenv("CAUSALATCH_PERF") != "1" {
		t.Skip("opt in with isolated performance Compose stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	id, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	otherTrace, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	const id1, id2 = "0000000000000001", "0000000000000002"
	client := &http.Client{Timeout: 5 * time.Second}
	storage := telemetry.ClickHouse{URL: perfClickHouse, User: "default", Client: client}
	link := telemetry.Link{TraceID: otherTrace, SpanID: id2}
	row := telemetry.Span{TraceID: id, SpanID: id1, RunID: id, Name: "chat", Start: 10, End: 20,
		Links: []telemetry.Link{link}, Events: []telemetry.Event{}, Resource: map[string]any{}, Attributes: map[string]any{}}
	other := row
	other.TraceID, other.SpanID, other.Links = otherTrace, id2, []telemetry.Link{}
	if err := storage.Insert(ctx, []telemetry.Span{row, other}); err != nil {
		t.Fatal(err)
	}
	reader := telemetry.Reader{ClickHouse: storage}
	rows, err := reader.ByTrace(ctx, id)
	if err != nil || len(rows) != 1 || len(rows[0].Links) != 1 || rows[0].Links[0] != (replay.Ref{TraceID: link.TraceID, SpanID: link.SpanID}) {
		t.Fatalf("trace projection lost its cross-trace link: %+v, %v", rows, err)
	}
	path := filepath.Join(t.TempDir(), "runtime.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}, Telemetry: reader}.Handler())
	defer server.Close()
	endpoint := server.URL + "/api/v1/incidents/" + id
	before, _ := requestAPI(t, ctx, client, endpoint, "", http.StatusOK)
	if err := storage.Insert(ctx, []telemetry.Span{row}); err != nil {
		t.Fatal(err)
	}
	if same, _ := requestAPI(t, ctx, client, endpoint, before, http.StatusNotModified); same != before || before == "" {
		t.Fatal("duplicate delivery changed replay")
	}
	row.End++
	if err := storage.Insert(ctx, []telemetry.Span{row}); err != nil {
		t.Fatal(err)
	}
	if count := perfNumber(t, ctx, client, "SELECT count() FROM causalatch.spans FINAL WHERE run_id={id:String}", id); count != 2 {
		t.Fatalf("replacement changed row count: %d", count)
	}
	if after, _ := requestAPI(t, ctx, client, endpoint, before, http.StatusOK); after == "" || after == before {
		t.Fatal("same-count replacement returned a stale validator")
	}
}

func measurePolls(t *testing.T, ctx context.Context, client *http.Client, endpoint, etag string, parallel int) ([]time.Duration, uint64) {
	t.Helper()
	type result struct {
		duration time.Duration
		status   int
		err      error
	}
	batch := make(chan result, parallel)
	var peak uint64
	samples := make([]time.Duration, 0, 32)
	var statuses [600]int
	if qualificationMode() {
		start := time.Now()
		defer func() {
			qualificationRequests(t, fmt.Sprintf("phase7-poll-%d", parallel), samples, time.Since(start), statuses)
		}()
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for len(samples) < cap(samples) {
		for range parallel {
			go func() {
				start := time.Now()
				var status int
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
				if err == nil {
					req.Header.Set("If-None-Match", etag)
					var res *http.Response
					res, err = client.Do(req)
					if err == nil {
						status = res.StatusCode
						if res.StatusCode != http.StatusNotModified || res.Header.Get("ETag") != etag {
							err = fmt.Errorf("unexpected poll response %d", res.StatusCode)
							if qualificationMode() {
								err = qualificationPollFailure(res, etag)
							}
						}
						res.Body.Close()
					}
				}
				batch <- result{time.Since(start), status, err}
			}()
		}
		var firstErr error
		for received := 0; received < parallel; {
			select {
			case sample := <-batch:
				statuses[sample.status]++
				if firstErr == nil {
					firstErr = sample.err
				}
				samples = append(samples, sample.duration)
				received++
			case <-ticker.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				peak = max(peak, m.HeapAlloc)
			}
		}
		if firstErr != nil {
			t.Fatal(firstErr)
		}
	}
	return samples, peak
}
