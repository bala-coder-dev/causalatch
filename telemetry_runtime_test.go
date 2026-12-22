package main

import (
	"path/filepath"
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

func TestRuntimeDependencyLinks(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "incident.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	recorder := tracetest.NewSpanRecorder()
	provider := sdk.NewTracerProvider(sdk.WithSpanProcessor(recorder))
	tracer := provider.Tracer("causalatch/runtime")
	clock := instantClock()
	ctx, root := startIncidentSpan(t.Context(), tracer, "run", clock.now())
	if err := runIncident(ctx, db, "run", time.Minute, clock); err != nil {
		t.Fatal(err)
	}
	replay, err := snapshot(db, "run")
	if err != nil {
		t.Fatal(err)
	}
	traceEvidence(ctx, tracer, replay)
	root.End(trace.WithTimestamp(clock.now()))

	spans := evidenceByRecord(recorder.Ended())
	for _, test := range []struct {
		id, parent string
		targets    []string
	}{
		{"triage", "incident", []string{"shared-mcp"}},
		{"routing", "incident", []string{"shared-mcp"}},
		{"lookup-1", "triage", []string{"shared-mcp"}},
		{"lookup-2", "lookup-retry", []string{"shared-mcp"}},
		{"routing-lookup", "routing", []string{"shared-mcp"}},
		{"join", "incident", []string{"lookup-finished", "routing-finished"}},
	} {
		assertEvidenceEdges(t, spans, test.id, test.parent, test.targets)
	}
}

func TestDependencyReferenceHandling(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdk.NewTracerProvider(sdk.WithSpanProcessor(recorder))
	tracer := provider.Tracer("causalatch/runtime")
	at := time.Now().Truncate(time.Millisecond)
	ctx, root := startIncidentSpan(t.Context(), tracer, "run", at)
	traceEvidence(ctx, tracer, Snapshot{ID: "run", Records: []Record{
		{ID: "incident", At: at.UnixMilli()},
		{ID: "a", Parent: "incident", At: at.UnixMilli(), Sequence: 1, WaitFor: []string{"missing", "b", "a", "b"}},
		{ID: "b", Parent: "a", At: at.Add(time.Millisecond).UnixMilli(), Sequence: 2, WaitFor: []string{"a"}},
	}})
	root.End(trace.WithTimestamp(at.Add(time.Millisecond)))
	spans := evidenceByRecord(recorder.Ended())
	assertEvidenceEdges(t, spans, "a", "incident", []string{"b"})
	assertEvidenceEdges(t, spans, "b", "a", []string{"a"})
}

func evidenceByRecord(spans []sdk.ReadOnlySpan) map[string]sdk.ReadOnlySpan {
	result := make(map[string]sdk.ReadOnlySpan)
	for _, span := range spans {
		for _, attr := range span.Attributes() {
			if attr.Key == "causalatch.record_id" {
				result[attr.Value.AsString()] = span
			}
		}
	}
	return result
}

func assertEvidenceEdges(t *testing.T, spans map[string]sdk.ReadOnlySpan, id, parent string, targets []string) {
	t.Helper()
	span, ancestor := spans[id], spans[parent]
	if span == nil || ancestor == nil || !span.Parent().Equal(ancestor.SpanContext()) {
		t.Fatalf("%s: expected parent %s", id, parent)
	}
	links := span.Links()
	if len(links) != len(targets) {
		t.Fatalf("%s: got %d links, want %v", id, len(links), targets)
	}
	for i, target := range targets {
		if spans[target] == nil || !links[i].SpanContext.IsValid() || !links[i].SpanContext.Equal(spans[target].SpanContext()) {
			t.Fatalf("%s: link %d should point to %s", id, i, target)
		}
	}
}
