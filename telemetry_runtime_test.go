package main

import (
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestHistoricalEvidenceTiming(t *testing.T) {
	collector := tracetest.NewSpanRecorder()
	provider := sdk.NewTracerProvider(sdk.WithSpanProcessor(collector))
	tracer := provider.Tracer("causalatch/runtime")
	at := time.Date(2025, 1, 2, 3, 4, 5, 123000000, time.UTC)
	end := at.Add(1500 * time.Millisecond)
	ctx, root := startIncidentSpan(t.Context(), tracer, "run", at.Add(900*time.Microsecond))
	traceEvidence(ctx, tracer, Snapshot{ID: "run", Records: []Record{
		{ID: "terminal", Parent: "verified", Kind: "incident.completed", At: end.UnixMilli(), Sequence: 4},
		{ID: "verified", Parent: "write-commit", Kind: "mutation.verified", At: end.UnixMilli(), Sequence: 3},
		{ID: "incident", Kind: "operation.started", At: at.UnixMilli(), Sequence: 1},
		{ID: "write-commit", Parent: "incident", Kind: "mutation.committed", At: end.UnixMilli(), Sequence: 2},
	}})
	root.End(trace.WithTimestamp(end))
	spans := collector.Ended()
	if len(spans) != 4 {
		t.Fatalf("got %d spans", len(spans))
	}
	parent := root.SpanContext().SpanID()
	for i, span := range spans[:3] {
		if span.Parent().SpanID() != parent || span.SpanContext().TraceID() != root.SpanContext().TraceID() ||
			!span.StartTime().Equal(end) || !span.EndTime().Equal(end) || len(span.Events()) != 1 || !span.Events()[0].Time.Equal(end) {
			t.Fatalf("bad historical span %d", i)
		}
		if !slices.Contains(span.Attributes(), attribute.Int("causalatch.sequence", i+2)) ||
			!slices.Contains(span.Attributes(), attribute.Bool("causalatch.evidence_point", true)) {
			t.Fatalf("missing point or sequence %d", i)
		}
		parent = span.SpanContext().SpanID()
	}
	envelope := spans[3]
	if !envelope.StartTime().Equal(at) || !envelope.EndTime().Equal(end) || len(envelope.Events()) != 1 || !envelope.Events()[0].Time.Equal(at) {
		t.Fatal("runtime envelope must bound persisted evidence and exclude export")
	}
}
