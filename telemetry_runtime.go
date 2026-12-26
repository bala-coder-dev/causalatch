package main

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func runtimeTracer(ctx context.Context, protocol string) (*sdk.TracerProvider, error) {
	var exporter sdk.SpanExporter
	var err error
	switch protocol {
	case "http":
		exporter, err = otlptracehttp.New(ctx)
	case "grpc":
		exporter, err = otlptracegrpc.New(ctx)
	default:
		return nil, fmt.Errorf("telemetry protocol must be http or grpc")
	}
	if err != nil {
		return nil, err
	}
	limits := sdk.NewSpanLimits()
	// This tracer exports the finite synthetic incident graph. Keep all of its dependency edges.
	limits.LinkCountLimit = -1
	return sdk.NewTracerProvider(sdk.WithBatcher(exporter), sdk.WithRawSpanLimits(limits), sdk.WithResource(
		resource.NewSchemaless(attribute.String("service.name", "causalatch-runtime")),
	)), nil
}

func startIncidentSpan(ctx context.Context, tracer trace.Tracer, id string, start time.Time) (context.Context, trace.Span) {
	return tracer.Start(ctx, "invoke_agent",
		trace.WithTimestamp(start.Truncate(time.Millisecond)),
		trace.WithAttributes(attribute.String("causalatch.run_id", id),
			attribute.String("causalatch.record_id", "incident"),
			attribute.String("gen_ai.operation.name", "invoke_agent")))
}

// Evidence spans describe durable points. Execution spans carry measured durations.
func traceEvidence(ctx context.Context, tracer trace.Tracer, replay Snapshot) {
	parents := map[string]context.Context{"incident": ctx}
	spans := map[string]trace.Span{"incident": trace.SpanFromContext(ctx)}
	var created []Record
	ordered := slices.Clone(replay.Records)
	slices.SortFunc(ordered, func(a, b Record) int {
		return cmp.Or(cmp.Compare(a.At, b.At), cmp.Compare(a.Sequence, b.Sequence), cmp.Compare(a.ID, b.ID))
	})
	records := make(map[string]Record, len(ordered))
	for _, record := range ordered {
		records[record.ID] = record
		if record.ID == "incident" {
			trace.SpanFromContext(ctx).AddEvent(record.Kind, trace.WithTimestamp(time.UnixMilli(record.At)),
				trace.WithAttributes(attribute.String("causalatch.event_kind", record.Kind)))
		}
	}
	var emit func(Record)
	emit = func(record Record) {
		if _, exists := parents[record.ID]; exists {
			return
		}
		parents[record.ID] = ctx
		parent := ctx
		if ancestor, ok := records[record.Parent]; ok {
			emit(ancestor)
			parent = parents[ancestor.ID]
		}
		at := time.UnixMilli(record.At)
		name := record.Kind
		if record.ID == "write-decision" {
			name = "policy.deadline_check"
		}
		if record.ID == "lookup-1" || record.ID == "lookup-2" || record.ID == "routing-lookup" {
			name = "execute_tool"
		}
		next, span := tracer.Start(parent, name, trace.WithTimestamp(at), trace.WithAttributes(
			attribute.String("causalatch.run_id", replay.ID),
			attribute.String("causalatch.record_id", record.ID),
			attribute.String("causalatch.event_kind", record.Kind),
			attribute.Int("causalatch.sequence", record.Sequence),
			attribute.Bool("causalatch.evidence_point", true),
		))
		parents[record.ID] = next
		spans[record.ID] = span
		created = append(created, record)
		if name == "execute_tool" {
			span.SetAttributes(attribute.String("gen_ai.operation.name", name), attribute.String("gen_ai.tool.name", "ticket_lookup"))
		}
		if record.Decision != "" {
			span.SetAttributes(attribute.String("causalatch.decision", record.Decision), attribute.Int64("causalatch.deadline_ms", record.Deadline), attribute.Int64("causalatch.elapsed_ms", record.Elapsed))
		}
		if record.Version > 0 {
			span.SetAttributes(attribute.Int("causalatch.ticket_version", record.Version))
		}
		if record.Failed {
			span.SetStatus(codes.Error, "")
		}
		span.AddEvent(record.Kind, trace.WithTimestamp(at))
	}
	for _, record := range ordered {
		emit(record)
	}
	// Resolve links only after every record has a real span context. Dependencies
	// can point forward in time or form cycles without affecting parent traversal.
	for _, record := range ordered {
		if len(record.WaitFor) == 0 {
			continue
		}
		span := spans[record.ID]
		seen := make(map[string]struct{}, len(record.WaitFor))
		for _, id := range record.WaitFor {
			if _, duplicate := seen[id]; duplicate {
				continue
			}
			seen[id] = struct{}{}
			target, exists := spans[id]
			if _, recordExists := records[id]; !recordExists || !exists || id == record.ID {
				continue
			}
			if targetContext := target.SpanContext(); targetContext.IsValid() {
				span.AddLink(trace.Link{SpanContext: targetContext})
			}
		}
	}
	for _, record := range created {
		spans[record.ID].End(trace.WithTimestamp(time.UnixMilli(record.At)))
	}
}

func startRuntimeSpan(ctx context.Context, run, name string) (context.Context, trace.Span) {
	return trace.SpanFromContext(ctx).TracerProvider().Tracer("causalatch/runtime").Start(ctx, name,
		trace.WithAttributes(attribute.String("causalatch.run_id", run)))
}

func traceUpdate(ctx context.Context, update runtimeUpdate, run, name string, operation func(*bolt.Tx) error) error {
	_, span := startRuntimeSpan(ctx, run, name)
	defer span.End()
	err := update(ctx, operation)
	if err != nil {
		span.SetStatus(codes.Error, "")
	}
	return err
}

func traceWait(ctx context.Context, run string, clock incidentClock, delay time.Duration) error {
	ctx, span := startRuntimeSpan(ctx, run, "tool.retry_attempt")
	defer span.End()
	err := clock.wait(ctx, delay)
	if err != nil {
		span.SetStatus(codes.Error, "")
	}
	return err
}
