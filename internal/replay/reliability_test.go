package replay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type unreliableSpans struct{ err error }

func (s unreliableSpans) ByRun(context.Context, string) ([]Span, error)   { return nil, s.err }
func (s unreliableSpans) ByTrace(context.Context, string) ([]Span, error) { return nil, s.err }

type partialSpans struct{ err error }

func (s partialSpans) ByRun(context.Context, string) ([]Span, error) {
	return []Span{{Ref: Ref{sampleRun, "0000000000000001"}, StartNS: 1, EndNS: 2}}, s.err
}

func (s partialSpans) ByTrace(ctx context.Context, id string) ([]Span, error) {
	return s.ByRun(ctx, id)
}

func TestReadErrorsCannotSupplyEvidence(t *testing.T) {
	broken := partialSpans{errors.New("response ended unexpectedly")}
	view, err := (Engine{Runtime: runtimeFixture{}, Telemetry: broken}).Replay(t.Context(), sampleRun)
	if err != nil || view.Explanation.TelemetryEvidence != "unavailable" || view.Explanation.Complete || len(view.Graph.Nodes) != 1 {
		t.Fatalf("partial telemetry included: %+v, %v", view, err)
	}
	view, err = (Engine{Runtime: runtimeFixture{ErrNotFound}, Telemetry: partialSpans{}}).Replay(t.Context(), sampleRun)
	if err != nil || view.Explanation.RuntimeEvidence != "missing" || len(view.Graph.Nodes) != 1 || view.Graph.Nodes[0].Source != "otel" {
		t.Fatalf("partial runtime included: %+v, %v", view, err)
	}
}

func TestPartialReadDoesNotReplaceCachedEvidence(t *testing.T) {
	cache := new(snapshotCache)
	good := Engine{Runtime: runtimeFixture{}, Telemetry: partialSpans{}}
	bad := Engine{Runtime: runtimeFixture{}, Telemetry: partialSpans{errors.New("interrupted response")}}
	get := func(e Engine, tag string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/incidents/"+sampleRun, nil)
		request.SetPathValue("runID", sampleRun)
		request.Header.Set("If-None-Match", tag)
		res := httptest.NewRecorder()
		e.detail(res, request, cache)
		return res
	}
	first := get(good, "")
	saved := cache.Load()
	if saved == nil || first.Code != 200 || first.Header().Get("ETag") == "" {
		t.Fatal("healthy response did not populate the cache")
	}
	failed := get(bad, "*")
	if failed.Code != 200 || failed.Header().Get("ETag") != "" || cache.Load() != saved || len(saved.evidence.spans) != 1 {
		t.Fatal("partial read validated or polluted the cache")
	}
	if get(good, first.Header().Get("ETag")).Code != 304 {
		t.Fatal("recovery did not revalidate against fresh evidence")
	}
}

func TestReplayBoundsDependencyFanout(t *testing.T) {
	spans := benchmarkSpans{{Ref: Ref{sampleRun, "0000000000000001"}, Links: make([]Ref, 4*MaxEvidence+1)}}
	if _, err := (Engine{Runtime: runtimeFixture{}, Telemetry: spans}).Replay(t.Context(), sampleRun); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected dependency limit, got %v", err)
	}
}

func TestReplayEnforcesSourceRowBoundary(t *testing.T) {
	spans := make(benchmarkSpans, MaxEvidence+1)
	engine := Engine{Runtime: runtimeFixture{}, Telemetry: spans[:MaxEvidence]}
	if _, err := engine.load(t.Context(), sampleRun); err != nil {
		t.Fatalf("exact limit rejected: %v", err)
	}
	engine.Telemetry = spans
	if _, err := engine.load(t.Context(), sampleRun); !errors.Is(err, ErrLimit) {
		t.Fatalf("over-limit result accepted: %v", err)
	}
}

func TestReplayStorageFailureBoundaries(t *testing.T) {
	opaque := errors.New("private storage error")
	for _, tc := range []struct {
		name               string
		runtime, telemetry error
		status             int
		marker             string
	}{
		{"telemetry unavailable", nil, opaque, 200, `"telemetryEvidence":"unavailable"`},
		{"telemetry cap", nil, ErrLimit, 422, "evidence limit"},
		{"both unavailable", ErrNotFound, opaque, 503, "evidence unavailable"},
		{"bolt failed", opaque, nil, 503, "evidence unavailable"},
		{"missing run", ErrNotFound, nil, 404, "incident not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := Engine{Runtime: runtimeFixture{tc.runtime}, Telemetry: unreliableSpans{tc.telemetry}}.Handler()
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/incidents/"+sampleRun, nil))
			body := recorder.Body.String()
			if recorder.Code != tc.status || !strings.Contains(body, tc.marker) || strings.Contains(body, opaque.Error()) {
				t.Fatal(recorder.Code, body)
			}
		})
	}
}

type blockingRuntime struct{ entered chan struct{} }

func (r blockingRuntime) RunIDs(ctx context.Context, _ string, _ int) ([]string, error) {
	_, err := r.Incident(ctx, "")
	return nil, err
}
func (r blockingRuntime) Incident(ctx context.Context, _ string) (RuntimeEvidence, error) {
	select {
	case r.entered <- struct{}{}:
		<-ctx.Done()
	case <-ctx.Done():
	}
	return RuntimeEvidence{}, ctx.Err()
}

func TestBackpressureAndCancellationReleaseSlots(t *testing.T) {
	entered := make(chan struct{}, 5)
	handler := Engine{Runtime: blockingRuntime{entered}}.Handler()
	start := func() (context.CancelFunc, <-chan int) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan int, 1)
		go func() {
			result := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/api/v1/incidents/"+sampleRun, nil).WithContext(ctx)
			handler.ServeHTTP(result, request)
			done <- result.Code
		}()
		return cancel, done
	}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("reader did not start")
		}
	}
	cancels := make([]context.CancelFunc, 0, 4)
	finished := make([]<-chan int, 0, 4)
	for range 4 {
		cancel, done := start()
		defer cancel()
		cancels = append(cancels, cancel)
		finished = append(finished, done)
		wait(entered)
	}
	overflow, cancelOverflow := context.WithTimeout(t.Context(), time.Second)
	defer cancelOverflow()
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() {
			busy := httptest.NewRecorder()
			handler.ServeHTTP(busy, httptest.NewRequest(http.MethodGet, "/api/v1/incidents/"+sampleRun, nil).WithContext(overflow))
			if busy.Code != 503 {
				t.Error("expected bounded overload", busy.Code)
			}
		})
	}
	group.Wait()
	select {
	case <-entered:
		t.Fatal("overload reached the reader")
	default:
	}
	for i, cancel := range cancels {
		cancel()
		select {
		case code := <-finished[i]:
			if code != 503 {
				t.Fatal(code)
			}
		case <-time.After(time.Second):
			t.Fatal("cancelled reader did not exit")
		}
	}
	cancel, done := start()
	defer cancel()
	wait(entered)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reused slot did not close")
	}
}

func TestParentCycleWalkHandlesLongChainsAndMissingParents(t *testing.T) {
	parents := []int{2, 3, 4, 2, 0, 5}
	cycles := parentCycles(parents)
	slices.Sort(cycles)
	if !slices.Equal(cycles, []int{1, 2, 3}) {
		t.Fatal(cycles)
	}
}
