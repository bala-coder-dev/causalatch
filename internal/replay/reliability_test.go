package replay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

type unreliableSpans struct{ err error }

func (s unreliableSpans) ByRun(context.Context, string) ([]Span, error)   { return nil, s.err }
func (s unreliableSpans) ByTrace(context.Context, string) ([]Span, error) { return nil, s.err }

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
	r.entered <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (r blockingRuntime) Incident(ctx context.Context, _ string) (RuntimeEvidence, error) {
	r.entered <- struct{}{}
	<-ctx.Done()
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
	busy := httptest.NewRecorder()
	overflow, cancelOverflow := context.WithTimeout(t.Context(), time.Second)
	defer cancelOverflow()
	handler.ServeHTTP(busy, httptest.NewRequest(http.MethodGet, "/api/v1/incidents/"+sampleRun, nil).WithContext(overflow))
	if busy.Code != 503 {
		t.Fatal("expected bounded overload", busy.Code)
	}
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
	parents := map[string]string{"before": "a", "a": "b", "b": "c", "c": "a", "orphan": "absent", "safe": "orphan"}
	cycles := parentCycles(parents)
	slices.Sort(cycles)
	if !slices.Equal(cycles, []string{"a", "b", "c"}) {
		t.Fatal(cycles)
	}
}
