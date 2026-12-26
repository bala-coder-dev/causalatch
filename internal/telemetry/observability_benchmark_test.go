package telemetry

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func BenchmarkDurableMetricsScrape(b *testing.B) {
	for _, batches := range []int{0, 1000} {
		b.Run(fmt.Sprint(batches), func(b *testing.B) {
			spool, _ := testSpool(b, durableLimits)
			for i := 1; i <= batches; i++ {
				if err := spool.admit(b.Context(), []Span{spoolTestRow(i)}); err != nil {
					b.Fatal(err)
				}
			}
			handler := NewDurableReceiver(spool, slog.New(slog.NewTextHandler(io.Discard, nil)))
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			b.ReportAllocs()
			for b.Loop() {
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				if res.Code != http.StatusOK {
					b.Fatal(res.Code)
				}
			}
		})
	}
}
