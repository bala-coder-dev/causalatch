package replay

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

type benchmarkSpans []Span

func (s benchmarkSpans) ByRun(context.Context, string) ([]Span, error) { return slices.Clone(s), nil }
func (s benchmarkSpans) ByTrace(ctx context.Context, id string) ([]Span, error) {
	return s.ByRun(ctx, id)
}

func BenchmarkIncidentPolling(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		spans := make(benchmarkSpans, size)
		for i := range spans {
			spans[i] = Span{Ref: Ref{sampleRun, fmt.Sprintf("%016x", i+1)}, StartNS: uint64(i + 1), EndNS: uint64(i + 2)}
			if i > 0 {
				spans[i].ParentID = spans[i-1].SpanID
			}
		}
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			handler := Engine{Runtime: runtimeFixture{}, Telemetry: spans}.Handler()
			path := "/api/v1/incidents/" + sampleRun
			first := httptest.NewRecorder()
			handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, path, nil))
			if first.Code != http.StatusOK || first.Header().Get("ETag") == "" {
				b.Fatal("initial snapshot missing")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				request := httptest.NewRequest(http.MethodGet, path, nil)
				request.Header.Set("If-None-Match", first.Header().Get("ETag"))
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if response.Code != http.StatusNotModified {
					b.Fatalf("conditional poll returned %d", response.Code)
				}
			}
		})
	}
}
