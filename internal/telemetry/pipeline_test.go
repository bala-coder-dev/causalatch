package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

const marker = "SECRET-fixture-ticket-content"

func pair(t *testing.T) (*collector.ExportTraceServiceRequest, []byte) {
	t.Helper()
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	key := func(k, v string) *common.KeyValue {
		return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
	}
	now := uint64(time.Now().UnixNano())
	parent := &trace.Span{TraceId: id, SpanId: []byte("parent01"), Name: "invoke_agent", StartTimeUnixNano: now, EndTimeUnixNano: now + 100}
	child := &trace.Span{TraceId: id, SpanId: []byte("child001"), ParentSpanId: parent.SpanId, Name: "chat", StartTimeUnixNano: now + 5, EndTimeUnixNano: now + 80,
		Attributes: []*common.KeyValue{key("causalatch.run_id", hex.EncodeToString(id)), key("gen_ai.request.model", "fixture-model"), key("gen_ai.input.messages", marker), key("gen_ai.tool.name", marker),
			{Key: "gen_ai.usage.input_tokens", Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: 42}}}},
		Status: &trace.Status{Code: trace.Status_STATUS_CODE_ERROR, Message: marker},
		Events: []*trace.Span_Event{{Name: "retry.scheduled", TimeUnixNano: now + 20, Attributes: []*common.KeyValue{key("exception.message", marker)}}},
	}
	return &collector.ExportTraceServiceRequest{ResourceSpans: []*trace.ResourceSpans{{Resource: &resource.Resource{Attributes: []*common.KeyValue{key("service.name", "fixture"), key("ticket.body", marker)}},
		ScopeSpans: []*trace.ScopeSpans{{Scope: &common.InstrumentationScope{Name: "fixture/test", Version: "1.0"}, Spans: []*trace.Span{parent, child}}},
	}}}, id
}

type bufferStore struct {
	rows    []Span
	failure error
}

func (s *bufferStore) Insert(_ context.Context, rows []Span) error {
	if s.failure != nil {
		return s.failure
	}
	s.rows = append(s.rows, rows...)
	return nil
}
func (s *bufferStore) Ping(context.Context) error { return nil }

func TestReceiver(t *testing.T) {
	store := &bufferStore{}
	handler := NewReceiver(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req, id := pair(t)
	scope := req.ResourceSpans[0].ScopeSpans[0]
	scope.Spans = append(scope.Spans, &trace.Span{})
	body, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	call := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	call.Header.Set("Content-Type", "application/x-protobuf")
	handler.ServeHTTP(response, call)
	var reply collector.ExportTraceServiceResponse
	if response.Code != 200 || proto.Unmarshal(response.Body.Bytes(), &reply) != nil || reply.GetPartialSuccess().GetRejectedSpans() != 1 {
		t.Fatalf("HTTP %d, partial success %v", response.Code, reply.GetPartialSuccess())
	}
	if len(store.rows) != 2 {
		t.Fatal(len(store.rows))
	}
	row := store.rows[1]
	source := scope.Spans[1]
	if row.TraceID != hex.EncodeToString(id) || row.SpanID != hex.EncodeToString(source.SpanId) ||
		row.ParentID != hex.EncodeToString(source.ParentSpanId) || row.Start != source.StartTimeUnixNano || row.End != source.EndTimeUnixNano ||
		len(row.Events) != 1 || row.Events[0].Time != source.Events[0].TimeUnixNano || row.Events[0].Name != "retry.scheduled" ||
		row.Status != 2 || row.Scope != "fixture/test" || row.Service != "fixture" || row.Attributes["gen_ai.usage.input_tokens"] != int64(42) {
		t.Fatalf("normalization mismatch: %+v", row)
	}
	persisted, _ := json.Marshal(store.rows)
	if bytes.Contains(persisted, []byte(marker)) || strings.Contains(response.Body.String(), marker) {
		t.Fatal("sensitive value escaped")
	}
	invalid := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(marker))
	invalid.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, invalid)
	if response.Code != 400 || strings.Contains(response.Body.String(), marker) {
		t.Fatal("unsafe malformed request response")
	}
}

func TestRetryableStorageFailure(t *testing.T) {
	store := &bufferStore{failure: errors.New(marker)}
	var logs bytes.Buffer
	handler := NewReceiver(store, slog.New(slog.NewTextHandler(&logs, nil)))
	req, _ := pair(t)
	body, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/x-protobuf")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 503 || len(store.rows) != 0 || strings.Contains(logs.String(), marker) || strings.Contains(response.Body.String(), marker) {
		t.Fatal("storage failure was not safely reported")
	}
}

func TestComposePipeline(t *testing.T) {
	if os.Getenv("CAUSALATCH_INTEGRATION") != "1" {
		t.Skip("set CAUSALATCH_INTEGRATION=1 with Compose running")
	}
	for _, protocol := range []string{"http", "grpc"} {
		t.Run(protocol, func(t *testing.T) {
			req, id := pair(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			switch protocol {
			case "http":
				body, _ := proto.Marshal(req)
				for range 2 {
					request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:4318/v1/traces", bytes.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					request.Header.Set("Content-Type", "application/x-protobuf")
					response, err := http.DefaultClient.Do(request)
					if err != nil {
						t.Fatal(err)
					}
					result, readErr := io.ReadAll(response.Body)
					response.Body.Close()
					if readErr != nil || response.StatusCode != 200 || bytes.Contains(result, []byte(marker)) {
						t.Fatalf("HTTP export status %d, read %v", response.StatusCode, readErr)
					}
				}
			case "grpc":
				conn, err := grpc.NewClient("127.0.0.1:4317", grpc.WithTransportCredentials(insecure.NewCredentials()))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				for range 2 {
					reply, err := collector.NewTraceServiceClient(conn).Export(ctx, req)
					if err != nil || reply.GetPartialSuccess().GetRejectedSpans() != 0 {
						t.Fatalf("gRPC export: %v", err)
					}
				}
			}
			query := func(sql string) string {
				t.Helper()
				cmd := exec.CommandContext(ctx, "docker", "compose", "exec", "-T", "clickhouse", "clickhouse-client", "--query", sql)
				cmd.Dir = "../.."
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				return strings.TrimSpace(string(out))
			}
			traceID := hex.EncodeToString(id)
			where := " WHERE trace_id = '" + traceID + "'"
			for {
				if query("SELECT count() FROM causalatch.spans FINAL"+where) == "2" {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("trace not persisted")
				case <-time.After(200 * time.Millisecond):
				}
			}
			out := query("SELECT * FROM causalatch.spans FINAL" + where + " FORMAT JSONEachRow")
			if strings.Contains(out, marker) || !strings.Contains(out, "retry.scheduled") || !strings.Contains(out, hex.EncodeToString([]byte("parent01"))) {
				t.Fatalf("unexpected persisted evidence: %s", out)
			}
			count := query("SELECT count() FROM causalatch.spans FINAL WHERE run_id = '" + traceID + "'")
			if count != "1" {
				t.Fatalf("incident query count: %s", count)
			}
		})
	}
}
