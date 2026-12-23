package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

const perfClickHouse = "http://127.0.0.1:18123/"
const perfCollector = "http://127.0.0.1:14318/v1/traces"

func TestPhase5LivePerformance(t *testing.T) {
	if os.Getenv("CAUSALATCH_PERF") != "1" {
		t.Skip("opt in with isolated performance Compose stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	client := &http.Client{Timeout: 10 * time.Second}
	path := filepath.Join(t.TempDir(), "perf.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reader := telemetry.Reader{ClickHouse: telemetry.ClickHouse{URL: perfClickHouse, User: "default", Client: client}}
	server := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}, Telemetry: reader}.Handler())
	defer server.Close()

	defer collectLoadResources(t)()
	sizes := []int{1000, 10000, 50000, 100000}
	if os.Getenv("CAUSALATCH_PERF_SMOKE") == "1" {
		sizes = sizes[:1]
	}
	for _, size := range sizes {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			traceID := make([]byte, 16)
			if qualificationMode() {
				copy(traceID, qualificationTrace("phase5"))
			} else if _, err := rand.Read(traceID); err != nil {
				t.Fatal(err)
			}
			run := hex.EncodeToString(traceID)
			activeBefore := perfNumber(t, ctx, client, "SELECT sum(bytes_on_disk) FROM system.parts WHERE database='causalatch' AND table='spans' AND active", "")
			started := time.Now()
			windows := perfIngest(t, ctx, client, traceID, size)
			elapsed := time.Since(started)
			activeAfter := perfNumber(t, ctx, client, "SELECT sum(bytes_on_disk) FROM system.parts WHERE database='causalatch' AND table='spans' AND active", "")
			t.Logf("spans=%d persisted_ms=%.2f spans_per_second=%.0f active_storage_delta_bytes=%d window_visibility_p95_ms=%.2f",
				size, milliseconds(elapsed), float64(size)/elapsed.Seconds(), activeAfter-activeBefore, milliseconds(percentile(windows, 95)))
			sql := "SELECT count() FROM causalatch.spans FINAL WHERE run_id={id:String}"
			began := time.Now()
			if count := perfNumber(t, ctx, client, sql, run); count != int64(size) {
				t.Fatal("missing persisted spans", count, size)
			}
			t.Logf("count_query_ms=%.2f", milliseconds(time.Since(began)))
			if size == 10000 {
				plan := perfQuery(t, ctx, client, "EXPLAIN indexes=1 "+sql, run)
				t.Logf("ClickHouse index plan:\n%s", plan)
			}
			endpoint := server.URL + "/api/v1/incidents/" + run
			if size > replay.MaxEvidence {
				status, _, _ := perfGET(t, ctx, client, endpoint)
				if status != 422 {
					t.Fatalf("expected resource cap, got %d", status)
				}
				t.Log("read_api_status=422 evidence cap")
				return
			}
			began = time.Now()
			rows, err := reader.ByRun(ctx, run)
			if err != nil || len(rows) != size {
				t.Fatal(len(rows), err)
			}
			t.Logf("clickhouse_evidence_read_ms=%.2f", milliseconds(time.Since(began)))
			samples := make([]time.Duration, 0, 30)
			var responseBytes int64
			var statusCodes [600]int
			requestStart := time.Now()
			requestEnd := requestStart
			if qualificationMode() {
				defer func() {
					qualificationRequests(t, "phase5-detail", samples, requestEnd.Sub(requestStart), statusCodes)
				}()
			}
			for range 30 {
				status, duration, length := perfGET(t, ctx, client, endpoint)
				requestEnd = time.Now()
				statusCodes[status]++
				samples = append(samples, duration)
				if status != 200 {
					t.Fatalf("expected status 200, got %d", status)
				}
				responseBytes = length
			}
			status, timeline, _ := perfGET(t, ctx, client, endpoint+"/timeline")
			if status != 200 {
				t.Fatal("timeline status", status)
			}
			t.Logf("api_samples=%d api_p50_ms=%.2f api_p95_ms=%.2f api_p99_ms=%.2f timeline_ms=%.2f response_bytes=%d",
				len(samples), milliseconds(percentile(samples, 50)), milliseconds(percentile(samples, 95)), milliseconds(percentile(samples, 99)), milliseconds(timeline), responseBytes)
			measureConcurrent(t, ctx, client, endpoint)
		})
	}
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/cpu/classes/gc/total:cpu-seconds"}}
	metrics.Read(sample)
	t.Logf("test_process_end_heap_bytes=%d cumulative_gc_cpu_seconds=%.3f", sample[0].Value.Uint64(), sample[1].Value.Float64())
}

func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
func percentile(samples []time.Duration, p int) time.Duration {
	ordered := slices.Clone(samples)
	slices.Sort(ordered)
	return ordered[(p*len(ordered)+99)/100-1]
}

func perfIngest(t *testing.T, ctx context.Context, client *http.Client, traceID []byte, size int) []time.Duration {
	t.Helper()
	runID := hex.EncodeToString(traceID)
	value := &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: runID}}
	attributes := []*common.KeyValue{{Key: "causalatch.run_id", Value: value}}
	at := uint64(time.Now().UnixNano())
	if qualificationMode() {
		at = 1_760_000_000_000_000_000
	}
	var visibility []time.Duration
	// Wait for each window before submitting another. The Collector exports in
	// batches of 128 and has a 64-entry in-memory queue.
	const windowSize = 4096
	for lo := 0; lo < size; lo += windowSize {
		start := time.Now()
		hi := min(size, lo+windowSize)
		spans := make([]*trace.Span, 0, hi-lo)
		for i := hi; i > lo; i-- {
			id := make([]byte, 8)
			binary.BigEndian.PutUint64(id, uint64(i))
			row := &trace.Span{TraceId: traceID, SpanId: id, Name: "chat", Attributes: attributes, StartTimeUnixNano: at + uint64(i), EndTimeUnixNano: at + uint64(i) + 10}
			if i > 1 {
				row.ParentSpanId = make([]byte, 8)
				binary.BigEndian.PutUint64(row.ParentSpanId, uint64(i-1))
			}
			spans = append(spans, row)
		}
		for index := 0; index < len(spans); index += 512 {
			batch := spans[index:min(len(spans), index+512)]
			message := &collector.ExportTraceServiceRequest{ResourceSpans: []*trace.ResourceSpans{{ScopeSpans: []*trace.ScopeSpans{{Spans: batch}}}}}
			body, err := proto.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, perfCollector, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-protobuf")
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := io.ReadAll(io.LimitReader(res.Body, 65536))
			res.Body.Close()
			response := &collector.ExportTraceServiceResponse{}
			if err != nil || res.StatusCode != 200 || proto.Unmarshal(payload, response) != nil || response.GetPartialSuccess().GetRejectedSpans() != 0 {
				t.Fatalf("collector did not accept batch, status=%d error=%v", res.StatusCode, err)
			}
		}
		deadline := time.Now().Add(30 * time.Second)
		for perfNumber(t, ctx, client, "SELECT count() FROM causalatch.spans FINAL WHERE trace_id={id:String}", runID) < int64(hi) {
			if time.Now().After(deadline) {
				t.Fatalf("visibility timeout at %d of %d spans", hi, size)
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
		visibility = append(visibility, time.Since(start))
	}
	return visibility
}

func perfNumber(t *testing.T, ctx context.Context, client *http.Client, sql, id string) int64 {
	t.Helper()
	raw := perfQuery(t, ctx, client, sql, id)
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func perfQuery(t *testing.T, ctx context.Context, client *http.Client, sql, id string) string {
	t.Helper()
	u, err := url.Parse(perfClickHouse)
	if err != nil {
		t.Fatal(err)
	}
	p := u.Query()
	p.Set("query", sql)
	if id != "" {
		p.Set("param_id", id)
	}
	u.RawQuery = p.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 65536))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("clickhouse status=%d: %v %s", res.StatusCode, err, body)
	}
	return string(body)
}

func perfGET(t *testing.T, ctx context.Context, client *http.Client, endpoint string) (int, time.Duration, int64) {
	t.Helper()
	started := time.Now()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	size, err := io.Copy(io.Discard, response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, time.Since(started), size
}

func measureConcurrent(t *testing.T, ctx context.Context, client *http.Client, endpoint string) {
	t.Helper()
	results := make(chan string, 8)
	start := make(chan struct{})
	for range cap(results) {
		go func() {
			<-start
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				results <- err.Error()
				return
			}
			res, err := client.Do(request)
			if err != nil {
				results <- err.Error()
				return
			}
			_, err = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if err != nil {
				results <- err.Error()
				return
			}
			results <- fmt.Sprint(res.StatusCode)
		}()
	}
	close(start)
	counts := map[string]int{}
	for range cap(results) {
		counts[<-results]++
	}
	if counts["200"] == 0 || counts["200"]+counts["503"] != cap(results) {
		t.Fatal("unexpected concurrent responses", counts)
	}
	encoded, _ := json.Marshal(counts)
	t.Logf("concurrent_requests=8 return_codes=%s", encoded)
}
