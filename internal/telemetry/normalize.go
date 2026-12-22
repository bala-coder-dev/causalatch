package telemetry

import (
	"bytes"
	"encoding/hex"
	"math"
	"regexp"
	"strings"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
)

type Event struct {
	Name       string         `json:"name"`
	Time       uint64         `json:"time_ns"`
	Attributes map[string]any `json:"attributes"`
}

type Link struct {
	TraceID string `json:"trace_id"`
	SpanID  string `json:"span_id"`
}

type Span struct {
	TraceID      string         `json:"trace_id"`
	SpanID       string         `json:"span_id"`
	ParentID     string         `json:"parent_span_id"`
	RunID        string         `json:"run_id"`
	RecordID     string         `json:"record_id"`
	Service      string         `json:"service_name"`
	Name         string         `json:"operation_name"`
	Kind         int32          `json:"span_kind"`
	Status       int32          `json:"status_code"`
	Start        uint64         `json:"start_ns"`
	End          uint64         `json:"end_ns"`
	Scope        string         `json:"scope_name"`
	ScopeVersion string         `json:"scope_version"`
	Resource     map[string]any `json:"resource_attributes"`
	Attributes   map[string]any `json:"span_attributes"`
	Events       []Event        `json:"events"`
	Links        []Link         `json:"links"`
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,95}$`)
var runID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func metadata(value string) string {
	lower := strings.ToLower(value)
	if !identifier.MatchString(value) || strings.Contains(lower, "secret") ||
		strings.Contains(lower, "password") || strings.Contains(lower, "bearer") ||
		strings.Contains(lower, "api_key") || strings.Contains(lower, "apikey") ||
		strings.Contains(lower, "sk-") || strings.Contains(lower, "ghp_") ||
		strings.HasPrefix(lower, "eyj") || strings.HasPrefix(lower, "akia") {
		return ""
	}
	return value
}

func attributes(values []*common.KeyValue) map[string]any {
	out := make(map[string]any)
	for _, item := range values {
		key, value := item.GetKey(), item.GetValue()
		switch key {
		case "causalatch.run_id":
			if id := value.GetStringValue(); runID.MatchString(id) {
				out[key] = id
			}
		case "service.name", "service.version", "telemetry.sdk.name", "telemetry.sdk.language", "telemetry.sdk.version",
			"causalatch.record_id", "causalatch.event_kind", "causalatch.decision",
			"gen_ai.operation.name", "gen_ai.provider.name", "gen_ai.request.model", "gen_ai.response.model",
			"gen_ai.tool.name", "error.type":
			if safe := metadata(value.GetStringValue()); safe != "" {
				out[key] = safe
			}
		case "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "causalatch.ticket_version",
			"causalatch.deadline_ms", "causalatch.elapsed_ms":
			if num, ok := value.GetValue().(*common.AnyValue_IntValue); ok && num.IntValue >= 0 {
				out[key] = num.IntValue
			}
		}
	}
	return out
}

func validID(id []byte, size int) bool {
	return len(id) == size && !bytes.Equal(id, make([]byte, size))
}

func normalize(req *collector.ExportTraceServiceRequest) ([]Span, int) {
	var rows []Span
	rejected := 0
	for _, resource := range req.GetResourceSpans() {
		res := attributes(resource.GetResource().GetAttributes())
		service, _ := res["service.name"].(string)
		for _, scope := range resource.GetScopeSpans() {
			for _, source := range scope.GetSpans() {
				start, end := source.GetStartTimeUnixNano(), source.GetEndTimeUnixNano()
				parent := source.GetParentSpanId()
				if !validID(source.GetTraceId(), 16) || !validID(source.GetSpanId(), 8) ||
					(len(parent) != 0 && (!validID(parent, 8) || bytes.Equal(parent, source.GetSpanId()))) ||
					start == 0 || end < start || end > math.MaxInt64 {
					rejected++
					continue
				}
				attrs := attributes(source.GetAttributes())
				run, _ := attrs["causalatch.run_id"].(string)
				record, _ := attrs["causalatch.record_id"].(string)
				row := Span{
					TraceID: hex.EncodeToString(source.GetTraceId()), SpanID: hex.EncodeToString(source.GetSpanId()),
					ParentID: hex.EncodeToString(parent), RunID: run, RecordID: record, Service: service,
					Name: metadata(source.GetName()), Kind: int32(source.GetKind()), Status: int32(source.GetStatus().GetCode()),
					Start: start, End: end, Scope: metadata(scope.GetScope().GetName()), ScopeVersion: metadata(scope.GetScope().GetVersion()),
					Resource: res, Attributes: attrs, Events: []Event{}, Links: []Link{},
				}
				for _, event := range source.GetEvents() {
					row.Events = append(row.Events, Event{metadata(event.GetName()), event.GetTimeUnixNano(), attributes(event.GetAttributes())})
				}
				for _, link := range source.GetLinks() {
					if validID(link.GetTraceId(), 16) && validID(link.GetSpanId(), 8) {
						row.Links = append(row.Links, Link{hex.EncodeToString(link.GetTraceId()), hex.EncodeToString(link.GetSpanId())})
					}
				}
				rows = append(rows, row)
			}
		}
	}
	return rows, rejected
}
