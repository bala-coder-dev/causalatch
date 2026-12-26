package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	"go.opentelemetry.io/otel/trace"
)

type consoleDemo struct {
	Good    string `json:"good"`
	Denied  string `json:"denied"`
	Failed  string `json:"failed"`
	Unknown string `json:"unknown"`
	Late    string `json:"late"`
}

func demoConfig(t *testing.T) (string, string) {
	t.Helper()
	manifest := os.Getenv("CAUSALATCH_DEMO_MANIFEST")
	if manifest == "" {
		t.Skip("explicit console demo fixture only")
	}
	path := os.Getenv("CAUSALATCH_DEMO_DB")
	if path == "" {
		path = filepath.Join("data", "causalatch.db")
	}
	return path, manifest
}

func TestSeedConsoleDemo(t *testing.T) {
	path, manifest := demoConfig(t)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var result consoleDemo
	for _, run := range []struct {
		target   *string
		scenario string
		deadline time.Duration
		publish  bool
	}{
		{&result.Good, "success", time.Minute, true}, {&result.Denied, "success", 800 * time.Millisecond, true},
		{&result.Failed, "tool-error", time.Minute, true}, {&result.Late, "success", time.Minute, false},
	} {
		id, err := newRunID()
		if err != nil {
			t.Fatal(err)
		}
		*run.target = id
		now := time.Now().Add(-2 * time.Second)
		clock := incidentClock{now: func() time.Time { return now }, wait: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }}
		if err := simulate(t.Context(), db, id, run.deadline, clock, run.scenario); err != nil {
			t.Fatal(err)
		}
		if run.publish {
			publishDemo(t, db, id)
		}
	}
	result.Unknown, err = newRunID()
	if err != nil {
		t.Fatal(err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		now := time.Now().UnixMilli()
		for i, row := range []Record{
			{ID: "incident", Kind: "operation.started"},
			{ID: "write-request", Kind: "mutation.requested", Parent: "incident"},
			{ID: "write-decision", Kind: "policy.evaluated", Parent: "write-request", Decision: "allowed"},
			{ID: "write-dispatch", Kind: "operation.dispatched", Parent: "write-decision"},
			{ID: "write-execution", Kind: "operation.executed", Parent: "write-dispatch"},
		} {
			row.Run, row.At, row.Sequence = result.Unknown, now+int64(i), i+1
			row.Operation, row.Resource = "fixture-write", "fixture-ticket"
			if err := putRecord(tx, row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, body, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDurableComposeInvestigation(t *testing.T) {
	if os.Getenv("CAUSALATCH_DURABLE_CONSOLE_INTEGRATION") != "1" {
		t.Skip("requires the packaged durable Compose console")
	}
	const origin = "http://127.0.0.1:8090"
	dir := os.Getenv("CAUSALATCH_CONSOLE_DATA_DIR")
	password := os.Getenv("CAUSALATCH_CONSOLE_PASSWORD")
	if dir == "" || password == "" {
		t.Fatal("requires a disposable runtime directory and console password")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	path := filepath.Join(dir, "causalatch.db")
	run, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-2 * time.Second)
	clock := incidentClock{now: func() time.Time { return now }, wait: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }}
	seedErr := runIncident(ctx, db, run, time.Minute, clock)
	if closeErr := db.Close(); seedErr != nil || closeErr != nil {
		t.Fatal(seedErr, closeErr)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	endpoint := origin + "/api/v1/incidents/" + run
	getPhase8(t, client, endpoint, "", http.StatusUnauthorized)
	login, err := json.Marshal(map[string]string{"username": "alice", "password": password})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/v1/session", bytes.NewReader(login))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", origin)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("packaged console login returned %d", response.StatusCode)
	}
	before := getPhase8(t, client, endpoint, "", http.StatusOK).investigation(t)
	assertPhase8Mutation(t, before, "COMMITTED")
	if before.Explanation.TelemetryEvidence != "missing" {
		t.Fatalf("authenticated reader could not query the warehouse: %s", before.Explanation.TelemetryEvidence)
	}
	// Publish after login so a working writer and fresh reader are both required.
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:24318/v1/traces")
	db, err = bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	publishDemo(t, db, run)
	for {
		res, err := fetchPhase8(ctx, client, endpoint, "")
		if err != nil || res.status != http.StatusOK {
			t.Fatalf("authenticated investigation failed: %d %v", res.status, err)
		}
		view := res.investigation(t)
		assertPhase8Mutation(t, view, "COMMITTED")
		if view.Explanation.TelemetryEvidence == "present" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("durable writer telemetry did not appear in the console")
		case <-time.After(250 * time.Millisecond):
		}
	}
	sql := func(query string) string {
		t.Helper()
		result, err := exec.CommandContext(ctx, "docker", "exec", "causalatch-durable-clickhouse-1", "clickhouse-client", "--query", query).CombinedOutput()
		if err != nil {
			t.Fatalf("ClickHouse evidence query: %v\n%s", err, result)
		}
		return strings.TrimSpace(string(result))
	}
	const container = "causalatch-durable-console-1"
	// Confirm the running service has the reader identity and only its
	// reader credential. A request from the same container without those
	// credentials must fail, even though the API read succeeded above.
	identity, err := exec.CommandContext(ctx, "docker", "exec", container, "sh", "-ec", `
test "$CLICKHOUSE_USER" = spool_reader
test "$CLICKHOUSE_PASSWORD_FILE" = /run/secrets/spool_reader
test -r "$CLICKHOUSE_PASSWORD_FILE"
test -z "${CLICKHOUSE_PASSWORD:-}"
test ! -e /run/secrets/spool_writer
if output=$(wget -S -O /dev/null "$CLICKHOUSE_URL?query=SELECT%20currentUser()" 2>&1); then
  exit 1
fi
case "$output" in
  *401*|*403*) ;;
  *) printf '%s\n' "$output"; exit 1 ;;
esac
`).CombinedOutput()
	if err != nil {
		t.Fatalf("packaged console reader identity check: %v\n%s", err, identity)
	}
	if got := sql("SHOW GRANTS FOR spool_reader"); !strings.HasPrefix(got, "GRANT SELECT(") ||
		!strings.HasSuffix(got, ") ON causalatch.spans TO spool_reader") || strings.Contains(got, "\n") {
		t.Fatalf("packaged console reader grants: %q", got)
	}
	t.Log("authenticated packaged console read authoritative evidence and fresh durable telemetry as spool_reader")
	t.Run("least_privilege_and_credential_recovery", func(t *testing.T) {
		qualifyDurableInvestigationAccess(t, run, password, client)
	})
}

func TestPublishConsoleLateTelemetry(t *testing.T) {
	path, manifest := demoConfig(t)
	body, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var result consoleDemo
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	publishDemo(t, db, result.Late)
}

func publishDemo(t *testing.T, db *bolt.DB, id string) {
	t.Helper()
	view, err := snapshot(db, id)
	if err != nil || len(view.Records) == 0 {
		t.Fatal("demo record lookup failed", err)
	}
	provider, err := runtimeTracer(t.Context(), "http")
	if err != nil {
		t.Fatal(err)
	}
	tracer := provider.Tracer("causalatch/runtime")
	ctx, root := startIncidentSpan(t.Context(), tracer, id, time.UnixMilli(view.Records[0].At))
	traceEvidence(ctx, tracer, view)
	root.End(trace.WithTimestamp(time.UnixMilli(view.Records[len(view.Records)-1].At)))
	shutdown, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := provider.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}
}
