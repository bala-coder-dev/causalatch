package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	collect "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	otlp "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

func TestDurableComposeRecovery(t *testing.T) {
	if os.Getenv("CAUSALATCH_DURABLE_INTEGRATION") != "1" {
		t.Skip("requires disposable compose.durable.yaml stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	const db = "causalatch-durable-clickhouse-1"
	const normalizer = "causalatch-durable-normalizer-1"
	const collector = "causalatch-durable-collector-1"
	sql := func(query string) string {
		return docker("exec", db, "clickhouse-client", "--query", query)
	}
	queryEventually := func(query, want string) {
		t.Helper()
		for ctx.Err() == nil {
			out, _ := exec.CommandContext(ctx, "docker", "exec", db, "clickhouse-client", "--query", query).Output()
			if strings.TrimSpace(string(out)) == want {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q from %s", want, query)
	}
	for _, container := range []string{db, normalizer} {
		if got := docker("inspect", "-f", "{{json .HostConfig.PortBindings}}", container); got != "{}" && got != "null" {
			t.Fatalf("%s has published ports: %s", container, got)
		}
	}
	if got := sql("SHOW GRANTS FOR spool_writer"); !strings.Contains(got, "GRANT SELECT, INSERT ON causalatch.spans") || strings.Contains(got, "GRANT OPTION") {
		t.Fatal(got)
	}
	if got := sql("SHOW GRANTS FOR spool_reader"); got != "GRANT SELECT ON causalatch.spans TO spool_reader" {
		t.Fatal(got)
	}
	if got := sql("SELECT groupArray(name) FROM (SELECT name FROM system.users ORDER BY name)"); got != "['default','spool_reader','spool_writer']" {
		t.Fatal(got)
	}
	// The bootstrap admin is usable through local docker exec only.
	if got := docker("exec", normalizer, "sh", "-c", "wget -S -O /dev/null 'http://clickhouse:8123/?query=SELECT%20currentUser()' 2>&1 || true"); !strings.Contains(got, "403") && !strings.Contains(got, "401") {
		t.Fatal("unauthenticated network request was not rejected", got)
	}
	if got := sql("SELECT create_table_query FROM system.tables WHERE database='causalatch' AND name='spans'"); !strings.Contains(got, "fsync_after_insert = 1") || !strings.Contains(got, "fsync_part_directory = 1") {
		t.Fatal("durable insert settings missing")
	}
	if got := docker("exec", normalizer, "stat", "-c", "%a:%u", "/spool", "/spool/telemetry.db"); got != "700:65532\n600:65532" {
		t.Fatal("unexpected spool permissions", got)
	}
	conn, err := grpc.NewClient("127.0.0.1:24317", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	grpcClient := collect.NewTraceServiceClient(conn)
	client := &http.Client{Timeout: 10 * time.Second}
	httpPost := func(request *collect.ExportTraceServiceRequest) (int, error) {
		body, err := proto.Marshal(request)
		if err != nil {
			return 0, err
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:24318/v1/traces", bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		r.Header.Set("Content-Type", "application/x-protobuf")
		response, err := client.Do(r)
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		return response.StatusCode, err
	}
	first, _ := pair(t)
	firstSpans := first.ResourceSpans[0].ScopeSpans[0].Spans
	traceID := make([]byte, 16)
	rand.Read(traceID)
	for _, span := range firstSpans {
		span.TraceId = traceID
	}
	second := proto.CloneOf(first)
	secondSpan := second.ResourceSpans[0].ScopeSpans[0].Spans[0]
	secondSpan.SpanId = []byte("grpcspan")
	second.ResourceSpans[0].ScopeSpans[0].Spans = []*otlp.Span{secondSpan}

	docker("stop", db)
	if code, err := httpPost(first); code != 200 || err != nil {
		t.Fatalf("HTTP did not acknowledge durable admission during outage: %d %v", code, err)
	}
	if got, err := grpcClient.Export(ctx, second); err != nil || got.GetPartialSuccess().GetRejectedSpans() != 0 || got.GetPartialSuccess().GetErrorMessage() != "" {
		t.Fatalf("gRPC did not acknowledge durable admission during outage: %v %v", got, err)
	}
	docker("kill", normalizer)
	if code, err := httpPost(first); err == nil && code < 400 {
		t.Fatalf("HTTP acknowledged while admission service was down: %d", code)
	}
	short, end := context.WithTimeout(ctx, 3*time.Second)
	_, grpcErr := grpcClient.Export(short, second)
	end()
	if grpcErr == nil {
		t.Fatal("gRPC acknowledged while admission service was down")
	}
	docker("kill", collector)
	docker("start", normalizer)
	docker("start", collector)
	for ctx.Err() == nil {
		if code, err := httpPost(first); code == 200 && err == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("the persisted spool could not reopen during outage")
	}
	conflict := proto.CloneOf(first)
	conflicting := conflict.ResourceSpans[0].ScopeSpans[0].Spans
	conflicting[0].SpanId = []byte("notadded")
	conflicting[1].EndTimeUnixNano++
	if code, err := httpPost(conflict); err != nil || code < 400 {
		t.Fatalf("conflict was acknowledged: %d %v", code, err)
	}
	if _, err := grpcClient.Export(ctx, conflict); err == nil {
		t.Fatal("gRPC acknowledged conflicting evidence")
	}
	docker("start", db)
	where := " WHERE trace_id='" + hex.EncodeToString(traceID) + "'"
	queryEventually("SELECT count() FROM causalatch.spans FINAL"+where, "3")
	if got := sql("SELECT end_ns FROM causalatch.spans FINAL" + where + " AND span_id='" + hex.EncodeToString(firstSpans[1].SpanId) + "'"); got != strconv.FormatUint(firstSpans[1].EndTimeUnixNano, 10) {
		t.Fatalf("first payload changed: %s", got)
	}
	if code, err := httpPost(first); err != nil || code != 200 {
		t.Fatalf("duplicate after delivery: %d %v", code, err)
	}
	// The fixture uses the local administrator to simulate physical retries.
	sql("SYSTEM STOP MERGES causalatch.spans")
	defer sql("SYSTEM START MERGES causalatch.spans")
	sql("INSERT INTO causalatch.spans SELECT * FROM causalatch.spans FINAL" + where)
	queryEventually("SELECT count() FROM causalatch.spans"+where, "6")
	queryEventually("SELECT count() FROM causalatch.spans FINAL"+where, "3")
	t.Log("pinned HTTP/gRPC acknowledgements, outage, forced container exits, writer isolation and three recovered FINAL rows verified")
}
