package telemetry

import (
	"encoding/binary"
	"testing"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
)

func BenchmarkNormalizeBatch(b *testing.B) {
	traceID := make([]byte, 16)
	traceID[0] = 1
	spans := make([]*trace.Span, 128)
	for i := range spans {
		id := make([]byte, 8)
		binary.BigEndian.PutUint64(id, uint64(i+1))
		spans[i] = &trace.Span{TraceId: traceID, SpanId: id, Name: "chat", StartTimeUnixNano: 1, EndTimeUnixNano: 2}
	}
	request := &collector.ExportTraceServiceRequest{ResourceSpans: []*trace.ResourceSpans{{ScopeSpans: []*trace.ScopeSpans{{Spans: spans}}}}}
	b.ReportAllocs()
	for range b.N {
		rows, rejected := normalize(request)
		if len(rows) != len(spans) || rejected != 0 {
			b.Fatal("invalid benchmark data")
		}
	}
}
