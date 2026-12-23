package telemetry

import (
	"bytes"
	"encoding/hex"
	"math"
	"reflect"
	"strings"

	"causalatch/internal/replay"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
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

// Only code-reviewed labels can be persisted. Unknown labels are blanked.
const evidenceKinds = "operation.started operation.finished operation.dispatched operation.executed dependency retry.scheduled policy.evaluated state.seeded mutation.requested mutation.committed mutation.rolled_back mutation.verified incident.completed incident.failed incident.denied incident.cancelled"

func permitted(value, vocabulary string) string {
	if value == "" {
		return ""
	}
	for label := range strings.SplitSeq(vocabulary, " ") {
		if value == label {
			return label
		}
	}
	return ""
}

var labelCatalog = map[string]string{
	"service.name":           "causalatch-runtime fixture unknown_service",
	"service.version":        "1.0",
	"telemetry.sdk.name":     "opentelemetry",
	"telemetry.sdk.language": "go",
	"telemetry.sdk.version":  "1.40.0",
	"causalatch.record_id":   "incident seed terminal shared-mcp triage routing lookup-1 routing-lookup routing-finished lookup-timeout lookup-retry lookup-2 lookup-finished join write-request write-decision write-dispatch write-execution write-commit rollback verified",
	"causalatch.event_kind":  evidenceKinds,
	"causalatch.decision":    "allowed denied",
	"gen_ai.operation.name":  "invoke_agent create_agent chat execute_tool embeddings text_completion generate_content",
	"gen_ai.provider.name":   "openai anthropic aws.bedrock azure.ai.inference gcp.vertex_ai",
	"gen_ai.request.model":   "fixture-model gpt-4o gpt-4o-mini",
	"gen_ai.response.model":  "fixture-model gpt-4o gpt-4o-mini",
	"gen_ai.tool.name":       "ticket_lookup",
	"error.type":             "timeout cancelled",
}

type attributeLocation int

const (
	resourceMetadata attributeLocation = iota
	spanMetadata
	eventMetadata
)

func attributes(values []*common.KeyValue, location attributeLocation) map[string]any {
	out := make(map[string]any)
	for _, item := range values {
		key, value := item.GetKey(), item.GetValue()
		resourceKey := strings.HasPrefix(key, "service.") || strings.HasPrefix(key, "telemetry.sdk.")
		if (location == resourceMetadata) != resourceKey {
			continue
		}
		if location == eventMetadata && key != "causalatch.event_kind" && key != "error.type" {
			continue
		}
		switch key {
		case "causalatch.run_id":
			if id := value.GetStringValue(); replay.ValidID(id, 16) {
				out[key] = id
			}
		case "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "causalatch.ticket_version",
			"causalatch.deadline_ms", "causalatch.elapsed_ms", "causalatch.sequence":
			if num, ok := value.GetValue().(*common.AnyValue_IntValue); ok && num.IntValue >= 0 {
				out[key] = num.IntValue
			}
		case "causalatch.evidence_point":
			if value.GetBoolValue() {
				out[key] = true
			}
		default:
			if safe := permitted(value.GetStringValue(), labelCatalog[key]); safe != "" {
				out[key] = safe
			}
		}
	}
	return out
}

func validSpan(source *trace.Span) bool {
	start, end := source.GetStartTimeUnixNano(), source.GetEndTimeUnixNano()
	traceID, spanID, parent := source.GetTraceId(), source.GetSpanId(), source.GetParentSpanId()
	if !validID(traceID, 16) || !validID(spanID, 8) || start == 0 || end < start || end > math.MaxInt64 {
		return false
	}
	if len(parent) != 0 && (!validID(parent, 8) || bytes.Equal(parent, spanID)) {
		return false
	}
	for _, event := range source.GetEvents() {
		at := event.GetTimeUnixNano()
		if at < start || at > end {
			return false
		}
	}
	for _, link := range source.GetLinks() {
		if !validID(link.GetTraceId(), 16) || !validID(link.GetSpanId(), 8) ||
			(bytes.Equal(link.GetTraceId(), traceID) && bytes.Equal(link.GetSpanId(), spanID)) {
			return false
		}
	}
	return true
}

type identity struct{ trace, span string }

// Parent IDs refer to the same trace. Missing parents can arrive in later batches.
func rejectParentCycles(rows []Span, indices map[identity]int) ([]Span, int) {
	state := make([]uint8, len(rows))
	cyclic := make([]bool, len(rows))
	var path []int
	for start := range rows {
		path = path[:0]
		for i := start; state[i] == 0; {
			state[i] = 1
			path = append(path, i)
			parent, found := indices[identity{rows[i].TraceID, rows[i].ParentID}]
			if !found {
				break
			}
			if state[parent] == 1 {
				for j := len(path) - 1; j >= 0; j-- {
					cyclic[path[j]] = true
					if path[j] == parent {
						break
					}
				}
				break
			}
			i = parent
		}
		for _, i := range path {
			state[i] = 2
		}
	}
	kept := rows[:0]
	for i, row := range rows {
		if !cyclic[i] {
			kept = append(kept, row)
		}
	}
	return kept, len(rows) - len(kept)
}

func validID(id []byte, size int) bool {
	return len(id) == size && !bytes.Equal(id, make([]byte, size))
}

func normalize(req *collector.ExportTraceServiceRequest) ([]Span, int) {
	return normalizeBatch(req, false)
}

// Durable admission may accept identical, already filtered rows in one batch.
// Development ingestion retains its existing partial-success behavior.
func normalizeBatch(req *collector.ExportTraceServiceRequest, durable bool) ([]Span, int) {
	var rows []Span
	rejected := 0
	indices := make(map[identity]int)
	for _, resource := range req.GetResourceSpans() {
		res := attributes(resource.GetResource().GetAttributes(), resourceMetadata)
		service, _ := res["service.name"].(string)
		for _, scope := range resource.GetScopeSpans() {
			for _, source := range scope.GetSpans() {
				start, end := source.GetStartTimeUnixNano(), source.GetEndTimeUnixNano()
				parent := source.GetParentSpanId()
				if !validSpan(source) {
					rejected++
					continue
				}
				key := identity{hex.EncodeToString(source.GetTraceId()), hex.EncodeToString(source.GetSpanId())}
				previous, exists := indices[key]
				if exists && !durable {
					rejected++
					continue
				}
				attrs := attributes(source.GetAttributes(), spanMetadata)
				run, _ := attrs["causalatch.run_id"].(string)
				record, _ := attrs["causalatch.record_id"].(string)
				row := Span{
					TraceID: key.trace, SpanID: key.span,
					ParentID: hex.EncodeToString(parent), RunID: run, RecordID: record, Service: service,
					Name: operationName(source.GetName()), Kind: int32(source.GetKind()), Status: int32(source.GetStatus().GetCode()),
					Start: start, End: end, Scope: permitted(scope.GetScope().GetName(), "causalatch/runtime fixture/test"), ScopeVersion: permitted(scope.GetScope().GetVersion(), "1.0"),
					Resource: res, Attributes: attrs, Events: []Event{}, Links: []Link{},
				}
				for _, event := range source.GetEvents() {
					row.Events = append(row.Events, Event{permitted(event.GetName(), evidenceKinds+" exception"), event.GetTimeUnixNano(), attributes(event.GetAttributes(), eventMetadata)})
				}
				for _, link := range source.GetLinks() {
					row.Links = append(row.Links, Link{hex.EncodeToString(link.GetTraceId()), hex.EncodeToString(link.GetSpanId())})
				}
				if exists {
					if !reflect.DeepEqual(rows[previous], row) {
						rejected++
					}
					continue
				}
				indices[key] = len(rows)
				rows = append(rows, row)
			}
		}
	}
	rows, cycles := rejectParentCycles(rows, indices)
	return rows, rejected + cycles
}

func operationName(value string) string {
	return permitted(value, evidenceKinds+" invoke_agent create_agent chat execute_tool embeddings text_completion generate_content policy.deadline_check incident.create policy.evaluate_and_dispatch database.commit database.verify tool.retry_attempt")
}
