package telemetry

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

var privateFixtures = []string{
	marker, "patient.privacy@example.invalid", "15550101347", "sk-example-AbCdEf999",
	"AIzaExampleTrackingKey123", "a-strong-password-543", "Summarize the confidential ticket please",
	"customer-5e457e0b", "gpt-4o-customer-acme-123", "retry.scheduled/acme123",
}

func addPrivacyFixtures(req *collector.ExportTraceServiceRequest, id []byte) {
	attr := func(key, value string) *common.KeyValue {
		return &common.KeyValue{Key: key, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: value}}}
	}
	base := req.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano
	for i, value := range privateFixtures {
		span := &trace.Span{TraceId: id, SpanId: []byte{255, 0, 0, 0, 0, 0, 0, byte(i)}, Name: value,
			StartTimeUnixNano: base, EndTimeUnixNano: base + 10,
			Attributes: []*common.KeyValue{
				attr("gen_ai.request.model", value), attr("gen_ai.tool.name", value), attr("gen_ai.operation.name", value),
				attr("causalatch.record_id", value), attr("causalatch.run_id", value), attr("causalatch.decision", value),
				attr("gen_ai.input.messages", value), attr("gen_ai.output.messages", value), attr("ticket.body", value),
			},
			Status: &trace.Status{Message: value},
			Events: []*trace.Span_Event{{Name: value, TimeUnixNano: base, Attributes: []*common.KeyValue{
				attr("causalatch.event_kind", value), attr("error.type", value), attr("exception.message", value),
			}}},
		}
		req.ResourceSpans = append(req.ResourceSpans, &trace.ResourceSpans{
			Resource: &resource.Resource{Attributes: []*common.KeyValue{
				attr("service.name", value), attr("service.version", value), attr("telemetry.sdk.version", value), attr("customer.id", value),
			}},
			ScopeSpans: []*trace.ScopeSpans{{Scope: &common.InstrumentationScope{Name: value, Version: value}, Spans: []*trace.Span{span}}},
		})
	}
}

func assertPrivate(t *testing.T, output string) {
	t.Helper()
	for i, value := range privateFixtures {
		if strings.Contains(output, value) {
			t.Fatalf("private fixture %d escaped", i)
		}
	}
}

func TestPrivacyCatalog(t *testing.T) {
	req, id := pair(t)
	addPrivacyFixtures(req, id)
	store := &bufferStore{}
	var logs bytes.Buffer
	handler := NewReceiver(store, slog.New(slog.NewTextHandler(&logs, nil)))
	body, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	post := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	post.Header.Set("Content-Type", "application/x-protobuf")
	handler.ServeHTTP(response, post)
	if response.Code != 200 || len(store.rows) != 2+len(privateFixtures) {
		t.Fatal("privacy test did not exercise all spans")
	}
	for _, row := range store.rows[2:] {
		if row.Name != "" || row.Service != "" || row.Scope != "" || row.ScopeVersion != "" || len(row.Attributes)+len(row.Resource) != 0 ||
			len(row.Events) != 1 || row.Events[0].Name != "" || len(row.Events[0].Attributes) != 0 {
			t.Fatal("unknown metadata survived catalog filtering")
		}
	}
	data, err := json.Marshal(store.rows)
	if err != nil {
		t.Fatal(err)
	}
	assertPrivate(t, string(data)+logs.String()+response.Body.String())
}

func TestSpanValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*trace.Span)
		valid  bool
	}{
		{"short trace", func(s *trace.Span) { s.TraceId = []byte{1} }, false},
		{"zero trace", func(s *trace.Span) { s.TraceId = make([]byte, 16) }, false},
		{"short span", func(s *trace.Span) { s.SpanId = []byte{1} }, false},
		{"zero span", func(s *trace.Span) { s.SpanId = make([]byte, 8) }, false},
		{"self parent", func(s *trace.Span) { s.ParentSpanId = s.SpanId }, false},
		{"short parent", func(s *trace.Span) { s.ParentSpanId = []byte{5} }, false},
		{"zero parent", func(s *trace.Span) { s.ParentSpanId = make([]byte, 8) }, false},
		{"absent parent", func(s *trace.Span) { s.ParentSpanId = []byte("unknown1") }, true},
		{"zero start", func(s *trace.Span) { s.StartTimeUnixNano = 0 }, false},
		{"end before start", func(s *trace.Span) { s.EndTimeUnixNano = s.StartTimeUnixNano - 1 }, false},
		{"start boundary", func(s *trace.Span) { s.Events[0].TimeUnixNano = s.StartTimeUnixNano }, true},
		{"end boundary", func(s *trace.Span) { s.Events[0].TimeUnixNano = s.EndTimeUnixNano }, true},
		{"max timestamp", func(s *trace.Span) { s.EndTimeUnixNano = math.MaxInt64; s.Events[0].TimeUnixNano = math.MaxInt64 }, true},
		{"overflow", func(s *trace.Span) { s.EndTimeUnixNano = math.MaxInt64 + 1 }, false},
		{"before span", func(s *trace.Span) { s.Events[0].TimeUnixNano = s.StartTimeUnixNano - 1 }, false},
		{"after span", func(s *trace.Span) { s.Events[0].TimeUnixNano = s.EndTimeUnixNano + 1 }, false},
		{"unformed link", func(s *trace.Span) { s.Links = []*trace.Span_Link{{TraceId: []byte{1}, SpanId: []byte{1}}} }, false},
		{"zero linked trace", func(s *trace.Span) {
			s.Links = []*trace.Span_Link{{TraceId: make([]byte, 16), SpanId: []byte("parent01")}}
		}, false},
		{"zero linked span", func(s *trace.Span) { s.Links = []*trace.Span_Link{{TraceId: s.TraceId, SpanId: make([]byte, 8)}} }, false},
		{"self link", func(s *trace.Span) { s.Links = []*trace.Span_Link{{TraceId: s.TraceId, SpanId: s.SpanId}} }, false},
		{"valid link", func(s *trace.Span) { s.Links = []*trace.Span_Link{{TraceId: s.TraceId, SpanId: []byte("parent01")}} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := pair(t)
			tc.mutate(req.ResourceSpans[0].ScopeSpans[0].Spans[1])
			rows, rejected := normalize(req)
			if (rejected == 0) != tc.valid || len(rows)+rejected != 2 {
				t.Fatalf("rows=%d rejected=%d", len(rows), rejected)
			}
		})
	}
}

func TestDuplicateAndCycleHandling(t *testing.T) {
	req, _ := pair(t)
	scope := req.ResourceSpans[0].ScopeSpans[0]
	duplicate := proto.CloneOf(scope.Spans[1])
	duplicate.Name = "execute_tool"
	scope.Spans = append(scope.Spans, duplicate)
	rows, rejected := normalize(req)
	if len(rows) != 2 || rejected != 1 || rows[1].Name != "chat" {
		t.Fatal("expected first valid identity to win")
	}
	scope.Spans[0].ParentSpanId = scope.Spans[1].SpanId
	rows, rejected = normalize(req)
	if len(rows) != 0 || rejected != 3 {
		t.Fatal("expected both cyclic spans and duplicate to be counted")
	}
}
