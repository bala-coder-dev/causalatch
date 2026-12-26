package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	collect "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	otlp "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestDurableComposeRecovery(t *testing.T) {
	if os.Getenv("CAUSALATCH_DURABLE_INTEGRATION") != "1" {
		t.Skip("requires disposable compose.durable.yaml stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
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
	metricsEventually := func(expected ...string) {
		t.Helper()
		stop := time.Now().Add(15 * time.Second)
		for {
			body := "\n" + docker("exec", normalizer, "wget", "-q", "-O", "-", "http://127.0.0.1:8080/metrics") + "\n"
			visible := true
			for _, item := range expected {
				visible = visible && strings.Contains(body, "\n"+item+"\n")
			}
			if visible {
				t.Log("live normalizer metrics verified", expected)
				return
			}
			if time.Now().After(stop) {
				t.Fatalf("normalizer metrics do not show %v: %s", expected, body)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	for _, container := range []string{db, normalizer} {
		if got := docker("inspect", "-f", "{{json .HostConfig.PortBindings}}", container); got != "{}" && got != "null" {
			t.Fatalf("%s has published ports: %s", container, got)
		}
	}
	for _, container := range []string{normalizer, collector} {
		format := "{{.HostConfig.Memory}} {{.HostConfig.MemorySwap}} {{.HostConfig.ReadonlyRootfs}}{{range .HostConfig.Ulimits}} {{.Name}}:{{.Soft}}:{{.Hard}}{{end}}"
		if got := docker("inspect", "-f", format, container); got != "268435456 268435456 true core:0:0" {
			t.Fatal("unexpected ingestion resource controls", container, got)
		}
	}
	if got := docker("inspect", "-f", "{{len .NetworkSettings.Networks}}", collector); got != "1" {
		t.Fatal("collector unexpectedly reaches more than the ingest network")
	}
	grants := strings.Split(strings.ReplaceAll(sql("SHOW GRANTS FOR spool_writer"), "\r", ""), "\n")
	slices.Sort(grants)
	if !slices.Equal(grants, []string{"GRANT SELECT ON system.tables TO spool_writer", "GRANT SELECT, INSERT ON causalatch.spans TO spool_writer"}) {
		t.Fatal(grants)
	}
	if got := sql("SHOW GRANTS FOR spool_reader"); !strings.HasPrefix(got, "GRANT SELECT(") ||
		!strings.HasSuffix(got, ") ON causalatch.spans TO spool_reader") || strings.Contains(got, "\n") {
		t.Fatal(got)
	}
	if got := sql("SELECT groupArray(name) FROM (SELECT name FROM system.users ORDER BY name)"); got != "['default','spool_reader','spool_writer']" {
		t.Fatal(got)
	}
	// The bootstrap admin is usable through local docker exec only.
	if got := docker("exec", normalizer, "sh", "-c", "wget -S -O /dev/null 'http://clickhouse:8123/?query=SELECT%20currentUser()' 2>&1 || true"); !strings.Contains(got, "403") && !strings.Contains(got, "401") {
		t.Fatal("unauthenticated network request was not rejected", got)
	}
	if secretFile := os.Getenv("CAUSALATCH_DURABLE_READER_FILE"); secretFile != "" {
		password, err := os.ReadFile(secretFile)
		if err != nil {
			t.Fatal(err)
		}
		queryAsReader := func(method, query string) string {
			t.Helper()
			header := base64.StdEncoding.EncodeToString([]byte("spool_reader:" + strings.TrimSpace(string(password))))
			cmd := exec.CommandContext(ctx, "docker", "exec", "-i", normalizer, "nc", "-w", "3", "clickhouse", "8123")
			request := fmt.Sprintf("%s /?query=%s HTTP/1.1\r\nHost: clickhouse\r\nAuthorization: Basic %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", method, url.QueryEscape(query), header)
			cmd.Stdin = strings.NewReader(request)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("reader permission probe failed: %v", err)
			}
			return strings.TrimSpace(string(out))
		}
		if got := queryAsReader("GET", "SELECT currentUser()"); !strings.Contains(got, "200 OK") || !strings.Contains(got, "spool_reader") {
			t.Fatal("reader probe did not authenticate")
		}
		if got := queryAsReader("POST", "INSERT INTO causalatch.spans SELECT * FROM causalatch.spans LIMIT 0"); !strings.Contains(got, "X-ClickHouse-Exception-Code: 497") {
			t.Fatal("reader INSERT permission was not denied")
		}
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
	metricsEventually("causalatch_spans_admitted_total 3", "causalatch_spool_pending_spans 3",
		"causalatch_spool_oldest_pending_known 1", "causalatch_spans_stored_total 0", `causalatch_delivery_state{state="destination"} 1`)
	if raw := docker("exec", normalizer, "cat", "/spool/telemetry.db"); strings.Contains(raw, marker) || !strings.Contains(raw, `"operation_name":"chat"`) {
		t.Fatal("persistent telemetry failed its privacy canary")
	}
	docker("kill", normalizer)
	if code, err := httpPost(first); err != nil || code != http.StatusServiceUnavailable {
		t.Fatalf("HTTP did not report a retryable outage: %d %v", code, err)
	}
	short, end := context.WithTimeout(ctx, 10*time.Second)
	_, grpcErr := grpcClient.Export(short, second)
	end()
	if status.Code(grpcErr) != codes.Unavailable {
		t.Fatal("gRPC did not report a retryable outage", grpcErr)
	}
	docker("kill", collector)
	client.CloseIdleConnections()
	docker("start", normalizer)
	docker("start", collector)
	bootDeadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(docker("logs", "--tail", "20", normalizer), "waiting for durable telemetry destination verification") {
		if time.Now().After(bootDeadline) {
			t.Fatal("offline normalizer startup did not wait for verification")
		}
		time.Sleep(250 * time.Millisecond)
	}
	// Probe the restarted Collector with empty requests. These exercise its
	// listeners without forwarding any spans to the normalizer.
	empty := &collect.ExportTraceServiceRequest{}
	for {
		if code, err := httpPost(empty); err == nil && code == http.StatusOK {
			break
		}
		if time.Now().After(bootDeadline) {
			t.Fatal("Collector HTTP listener did not restart")
		}
		time.Sleep(250 * time.Millisecond)
	}
	ready, stopReady := context.WithDeadline(ctx, bootDeadline)
	_, readyErr := grpcClient.Export(ready, empty, grpc.WaitForReady(true))
	stopReady()
	if readyErr != nil {
		t.Fatal("Collector gRPC listener did not restart", readyErr)
	}
	if code, err := httpPost(first); err != nil || code != http.StatusServiceUnavailable {
		t.Fatalf("offline restart did not reject HTTP admission: %d %v", code, err)
	}
	if _, err := grpcClient.Export(ctx, second); status.Code(err) != codes.Unavailable {
		t.Fatal("offline restart did not reject gRPC admission", err)
	}
	docker("start", db)
	where := " WHERE trace_id='" + hex.EncodeToString(traceID) + "'"
	queryEventually("SELECT count() FROM causalatch.spans FINAL"+where, "3")
	metricsEventually("causalatch_spans_stored_total 3", "causalatch_spool_pending_spans 0", "causalatch_spool_quarantine_spans 0")
	conflict := proto.CloneOf(first)
	conflicting := conflict.ResourceSpans[0].ScopeSpans[0].Spans
	conflicting[0].SpanId = []byte("notadded")
	conflicting[1].EndTimeUnixNano++
	if code, err := httpPost(conflict); err != nil || code != http.StatusBadRequest {
		t.Fatalf("HTTP did not report a permanent conflict: %d %v", code, err)
	}
	if _, err := grpcClient.Export(ctx, conflict); status.Code(err) != codes.InvalidArgument {
		t.Fatal("gRPC did not report a permanent conflict", err)
	}
	if got := sql("SELECT * FROM causalatch.spans FINAL" + where + " FORMAT JSONEachRow"); strings.Contains(got, marker) {
		t.Fatal("filtered marker reached ClickHouse")
	}
	for _, container := range []string{normalizer, collector} {
		if got := docker("logs", "--tail", "150", container); strings.Contains(got, marker) {
			t.Fatal("filtered marker reached service logs")
		}
	}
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

	sql("CREATE TABLE causalatch.spans_replacement AS causalatch.spans")
	defer sql("DROP TABLE causalatch.spans_replacement SYNC")
	sql("EXCHANGE TABLES causalatch.spans AND causalatch.spans_replacement")
	restore := true
	defer func() {
		if restore {
			sql("EXCHANGE TABLES causalatch.spans AND causalatch.spans_replacement")
		}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if logs := docker("logs", "--tail", "20", normalizer); strings.Contains(logs, "destination identity changed; admission blocked") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("idle worker did not identify the replacement ClickHouse table")
		}
		time.Sleep(250 * time.Millisecond)
	}
	if code, err := httpPost(first); err != nil || code != http.StatusServiceUnavailable {
		t.Fatalf("live receiver accepted admission after detecting a replacement: %d %v", code, err)
	}
	metricsEventually("causalatch_spool_destination_mismatch 1", "causalatch_spool_admission_headroom 0", `causalatch_delivery_state{state="mismatch"} 1`)
	docker("restart", normalizer)
	deadline = time.Now().Add(20 * time.Second)
	for {
		if logs := docker("logs", "--tail", "20", normalizer); strings.Contains(logs, `"msg":"normalizer exited","error":"durable telemetry destination identity changed"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("normalizer started with a positively identified UUID mismatch")
		}
		time.Sleep(250 * time.Millisecond)
	}
	sql("EXCHANGE TABLES causalatch.spans AND causalatch.spans_replacement")
	restore = false
	if got := sql("SELECT count() FROM causalatch.spans_replacement"); got != "0" {
		t.Fatal("replacement received queued evidence", got)
	}
	docker("start", normalizer)
	for ctx.Err() == nil {
		if code, err := httpPost(first); code == http.StatusOK && err == nil {
			t.Log("real ClickHouse table replacement blocked live admission and startup; original table restored the retry")
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("normalizer did not recover after restoring the original destination")
}
