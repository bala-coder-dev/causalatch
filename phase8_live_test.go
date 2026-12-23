package main

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
)

type phase8Transport func(*http.Request) (*http.Response, error)

func (f phase8Transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func phase8Span(run string) telemetry.Span {
	return telemetry.Span{TraceID: run, SpanID: "0000000000000001", RunID: run, RecordID: "write-commit",
		Name: "mutation.committed", Start: 10, End: 20, Links: []telemetry.Link{}, Events: []telemetry.Event{},
		Resource: map[string]any{}, Attributes: map[string]any{}}
}

func TestPhase8LiveCrossStoreViews(t *testing.T) {
	if os.Getenv("CAUSALATCH_PERF") != "1" {
		t.Skip("opt in with isolated performance Compose stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	runtimeFirst, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	telemetryFirst, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "both.db")
	seedPhase8Runtime(t, path, runtimeFirst)
	writer := telemetry.ClickHouse{URL: perfClickHouse, User: "default", Client: &http.Client{Timeout: 5 * time.Second}}
	insert := func(s telemetry.Span) error { return writer.Insert(ctx, []telemetry.Span{s}) }
	reached, allow := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var holdNext atomic.Bool
	reader := writer
	reader.Client = &http.Client{Timeout: 5 * time.Second, Transport: phase8Transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("param_id") == telemetryFirst && holdNext.CompareAndSwap(true, false) {
			close(reached)
			select {
			case <-allow:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	server := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}, Telemetry: telemetry.Reader{ClickHouse: reader}}.Handler())
	defer server.Close()
	// Release a blocked request before the server shuts down, including on failure.
	defer once.Do(func() { close(allow) })
	client := server.Client()
	a := server.URL + "/api/v1/incidents/" + runtimeFirst
	b := server.URL + "/api/v1/incidents/" + telemetryFirst
	before := getPhase8(t, client, a, "", 200)
	beforeView := before.investigation(t)
	if beforeView.Explanation.TelemetryEvidence != "missing" || beforeView.Explanation.Complete {
		t.Fatal("missing telemetry looked complete")
	}
	assertPhase8Mutation(t, beforeView, "COMMITTED")
	originalA := phase8Span(runtimeFirst)
	if err := insert(originalA); err != nil {
		t.Fatal(err)
	}
	aTag := getPhase8(t, client, a, before.tag, 200).tag
	if aTag == "" || aTag == before.tag {
		t.Fatal("delayed telemetry did not change the validator")
	}
	if err := insert(originalA); err != nil {
		t.Fatal(err)
	}
	getPhase8(t, client, a, aTag, 304)
	originalB := phase8Span(telemetryFirst)
	if err := insert(originalB); err != nil {
		t.Fatal(err)
	}
	oldB := getPhase8(t, client, b, "", 200)
	assertPhase8Mutation(t, oldB.investigation(t), "")
	holdNext.Store(true)
	type pending struct {
		res phase8Reply
		err error
	}
	oldRead := make(chan pending, 1)
	go func() {
		res, err := fetchPhase8(ctx, client, b, oldB.tag)
		oldRead <- pending{res, err}
	}()
	select {
	case <-reached: // bbolt read already completed and found no records.
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	replacement := originalB
	replacement.End++
	writes := make(chan error, 2)
	go func() { writes <- writePhase8Runtime(ctx, path, telemetryFirst) }()
	go func() { writes <- insert(replacement) }()
	for range 2 {
		if err := <-writes; err != nil {
			t.Fatal(err)
		}
	}
	fresh := getPhase8(t, client, b, oldB.tag, 200)
	assertPhase8Mutation(t, fresh.investigation(t), "COMMITTED")
	once.Do(func() { close(allow) })
	result := <-oldRead
	if result.err != nil || result.res.status != 200 || result.res.tag == oldB.tag || result.res.tag == fresh.tag {
		t.Fatalf("overlapping read did not preserve its own evidence: status %d, %v", result.res.status, result.err)
	}
	assertPhase8Mutation(t, result.res.investigation(t), "")
	// Poll two incidents in parallel across multiple waves. The slower read
	// may have replaced the single cache slot, but cannot validate stale data.
	for range 6 {
		var group sync.WaitGroup
		for _, p := range []struct{ endpoint, tag string }{{a, aTag}, {b, fresh.tag}, {a, aTag}, {b, fresh.tag}} {
			group.Go(func() {
				res, err := fetchPhase8(ctx, client, p.endpoint, p.tag)
				if err != nil || res.status != 304 || res.tag != p.tag || len(res.body) != 0 {
					t.Errorf("parallel poll returned %d with validator %q and error %v", res.status, res.tag, err)
				}
			})
		}
		group.Wait()
	}
	getPhase8(t, client, b, result.res.tag, 200)
}

func TestPhase8LiveRestartDuringRead(t *testing.T) {
	if os.Getenv("CAUSALATCH_PERF") != "1" || os.Getenv("CAUSALATCH_PERF_RESTART") != "1" {
		t.Skip("opt in to restarting the isolated performance database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if qualificationMode() {
		defer collectLoadResources(t)()
	}
	const name = "causalatch-perf-clickhouse-1"
	docker := func(args ...string) string {
		t.Helper()
		output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", args[0], err, output)
		}
		return strings.TrimSpace(string(output))
	}
	if docker("inspect", "--format", `{{index .Config.Labels "com.docker.compose.project"}}/{{index .Config.Labels "com.docker.compose.service"}}`, name) != "causalatch-perf/clickhouse" {
		t.Fatal("wrong Compose database")
	}
	stopped := false
	defer func() {
		if stopped {
			cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := exec.CommandContext(cleanup, "docker", "start", name).Run(); err != nil {
				t.Errorf("restore performance database: %v", err)
			}
		}
	}()
	run, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	if qualificationMode() {
		run = hex.EncodeToString(qualificationTrace("phase8"))
	}
	path := filepath.Join(t.TempDir(), "restart.db")
	seedPhase8Runtime(t, path, run)
	plain := &http.Client{Timeout: 5 * time.Second}
	traceID, err := hex.DecodeString(run)
	if err != nil {
		t.Fatal(err)
	}
	perfIngest(t, ctx, plain, traceID, 32)
	queryID := "phase8-restart-" + run
	var inject atomic.Bool
	client := &http.Client{Timeout: 5 * time.Second, Transport: phase8Transport(func(r *http.Request) (*http.Response, error) {
		if inject.CompareAndSwap(true, false) {
			request := r.Clone(r.Context())
			params := request.URL.Query()
			params.Set("query_id", queryID)
			params.Set("max_block_size", "8")
			params.Set("function_sleep_max_microseconds_per_block", "10000000")
			params.Set("query", strings.Replace(params.Get("query"), " ORDER BY ", " AND sleepEachRow(0.2) = 0 ORDER BY ", 1))
			request.URL.RawQuery = params.Encode()
			return http.DefaultTransport.RoundTrip(request)
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	storage := telemetry.ClickHouse{URL: perfClickHouse, User: "default", Client: client}
	server := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}, Telemetry: telemetry.Reader{ClickHouse: storage}}.Handler())
	defer server.Close()
	endpoint := server.URL + "/api/v1/incidents/" + run
	warm := getPhase8(t, server.Client(), endpoint, "", 200)
	assertPhase8Mutation(t, warm.investigation(t), "COMMITTED")
	inject.Store(true)
	result := make(chan phase8Reply, 1)
	requestErr := make(chan error, 1)
	injectionStart := time.Now()
	go func() {
		res, err := fetchPhase8(ctx, server.Client(), endpoint, warm.tag)
		result <- res
		requestErr <- err
	}()
	for perfNumber(t, ctx, plain, "SELECT count() FROM system.processes WHERE query_id={id:String}", queryID) == 0 {
		select {
		case early := <-result:
			t.Fatalf("query finished before restart injection: status=%d, err=%v", early.status, <-requestErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	if qualificationMode() {
		t.Logf("qualification_stage=query_visible elapsed_ms=%.2f", milliseconds(time.Since(injectionStart)))
	}
	stopped = true
	stopStart := time.Now()
	docker("stop", "--time", "0", name)
	interrupted, err := <-result, <-requestErr
	if qualificationMode() {
		t.Logf("qualification_stage=interrupted_poll elapsed_ms=%.2f since_stop_ms=%.2f status=%d etag_present=%t error=%v",
			milliseconds(time.Since(injectionStart)), milliseconds(time.Since(stopStart)), interrupted.status, interrupted.tag != "", err)
	}
	if err != nil || interrupted.status != 200 || interrupted.tag != "" {
		t.Fatalf("interrupted query returned %d, ETag %q, error %v", interrupted.status, interrupted.tag, err)
	}
	view := interrupted.investigation(t)
	if view.Explanation.TelemetryEvidence != "unavailable" || view.Explanation.Complete {
		t.Fatal("interrupted ClickHouse read appeared complete")
	}
	assertPhase8Mutation(t, view, "COMMITTED")
	recoveryStart := time.Now()
	docker("start", name)
	stopped = false
	for storage.Ping(ctx) != nil {
		select {
		case <-ctx.Done():
			t.Fatal("ClickHouse failed to recover", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	getPhase8(t, server.Client(), endpoint, warm.tag, 304)
	after := getPhase8(t, server.Client(), endpoint, "", 200)
	if qualificationMode() {
		t.Logf("qualification_stage=recovered elapsed_ms=%.2f same_etag=%t same_body=%t", milliseconds(time.Since(recoveryStart)),
			after.tag == warm.tag, string(after.body) == string(warm.body))
	}
	if after.tag != warm.tag || string(after.body) != string(warm.body) {
		t.Fatal("recovering the database changed the saved evidence")
	}
}
