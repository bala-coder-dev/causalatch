package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"causalatch/internal/replay"
)

func TestAuthenticatedInvestigationRequiresReaderCredential(t *testing.T) {
	file := filepath.Join(t.TempDir(), "reader")
	if err := os.WriteFile(file, []byte("disposable-reader-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, user, path, password, want string }{
		{"default", "default", file, "", "requires the spool_reader identity"},
		{"writer", "spool_writer", file, "", "requires the spool_reader identity"},
		{"unset user", "", file, "", "requires the spool_reader identity"},
		{"unset file", "spool_reader", "", "", "requires the spool_reader identity"},
		{"missing file", "spool_reader", file + ".missing", "", "password file unavailable"},
		{"environment password", "spool_reader", file, "fixture", "requires a dedicated user and an endpoint"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("CLICKHOUSE_URL", "http://127.0.0.1:8123/")
			t.Setenv("CLICKHOUSE_USER", test.user)
			t.Setenv("CLICKHOUSE_PASSWORD_FILE", test.path)
			t.Setenv("CLICKHOUSE_PASSWORD", test.password)
			if err := serveInvestigation("127.0.0.1:0", "runtime.db", "unused-console-assets"); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("reader configuration error: %v", err)
			}
		})
	}
}

func qualifyDurableInvestigationAccess(t *testing.T, run, consolePassword string, client *http.Client) {
	const database = "causalatch-durable-clickhouse-1"
	const console = "causalatch-durable-console-1"
	const origin = "http://127.0.0.1:8090"
	endpoint := origin + "/api/v1/incidents/" + run
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	docker := func(args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s failed: %v", args[0], err)
		}
		return out
	}
	admin := func(query string) string {
		return strings.TrimSpace(string(docker("exec", database, "clickhouse-client", "--query", query)))
	}
	readerPath := os.Getenv("CAUSALATCH_DURABLE_READER_FILE")
	secret, err := os.ReadFile(readerPath)
	if err != nil || len(secret) == 0 {
		t.Fatal("disposable ClickHouse reader secret unavailable")
	}
	readerQuery := func(user, password, query string) (int, string, string) {
		t.Helper()
		auth := ""
		if user != "" {
			auth = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password)) + "\r\n"
		}
		cmd := exec.CommandContext(ctx, "docker", "exec", "-i", console, "nc", "-w", "3", "clickhouse", "8123")
		cmd.Stdin = strings.NewReader("POST /?query=" + url.QueryEscape(query) + " HTTP/1.1\r\nHost: clickhouse\r\n" + auth + "Content-Length: 0\r\nConnection: close\r\n\r\n")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("warehouse authorization probe failed: %v", err)
		}
		res, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(out)), nil)
		if err != nil {
			t.Fatal("invalid warehouse authorization response", err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return res.StatusCode, res.Header.Get("X-ClickHouse-Exception-Code"), ""
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 8192))
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, "", strings.TrimSpace(string(body))
	}
	password := strings.TrimRight(string(secret), "\r\n")
	if status, _, body := readerQuery("spool_reader", password, "SELECT currentUser()"); status != 200 || body != "spool_reader" {
		t.Fatal("ClickHouse did not authenticate the console reader", status)
	}
	for _, attempt := range []struct{ user, password string }{{"", ""}, {"default", ""}, {"spool_reader", "incorrect"}} {
		if status, _, _ := readerQuery(attempt.user, attempt.password, "SELECT currentUser()"); status != 401 && status != 403 {
			t.Fatalf("ClickHouse accepted missing, default, or invalid credentials: %d", status)
		}
	}
	grant := admin("SHOW GRANTS FOR spool_reader")
	columns, suffix, ok := strings.Cut(strings.TrimPrefix(grant, "GRANT SELECT("), ") ON causalatch.spans TO spool_reader")
	want := []string{"end_ns", "links", "operation_name", "parent_span_id", "record_id", "run_id", "span_id", "start_ns", "status_code", "trace_id"}
	got := strings.Split(strings.ReplaceAll(columns, " ", ""), ",")
	slices.Sort(got)
	if !strings.HasPrefix(grant, "GRANT SELECT(") || !ok || suffix != "" || !slices.Equal(got, want) {
		t.Fatalf("unexpected ClickHouse reader grants: %q", grant)
	}
	admin("CREATE TABLE causalatch.sec2_unrelated (value String) ENGINE=Memory")
	defer admin("DROP TABLE IF EXISTS causalatch.sec2_unrelated SYNC")
	for _, query := range []string{
		"SELECT value FROM causalatch.sec2_unrelated", "SELECT span_attributes FROM causalatch.spans LIMIT 1",
		"SELECT name FROM system.users", "SELECT query FROM system.query_log LIMIT 1",
		"INSERT INTO causalatch.spans SELECT * FROM causalatch.spans LIMIT 0",
		"ALTER TABLE causalatch.spans ADD COLUMN sec2_denied UInt8",
		"DROP TABLE causalatch.sec2_unrelated", "CREATE TABLE causalatch.sec2_denied (n UInt8) ENGINE=Memory",
		"SYSTEM STOP MERGES causalatch.spans",
	} {
		if status, code, _ := readerQuery("spool_reader", password, query); status == 200 || code != "497" {
			t.Fatalf("ClickHouse did not deny %q with an access error: HTTP %d, exception %q", query, status, code)
		}
	}
	t.Log("ClickHouse confirmed spool_reader, exact replay columns, and denials for writes, unrelated data, and administration")

	waitEvidence := func(client *http.Client, tag, state string) phase8Reply {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for ctx.Err() == nil && time.Now().Before(deadline) {
			result, err := fetchPhase8(ctx, client, endpoint, tag)
			if err == nil && result.status == 200 {
				view := result.investigation(t)
				assertPhase8Mutation(t, view, "COMMITTED")
				if view.Explanation.TelemetryEvidence == state {
					if state == "unavailable" && (result.tag != "" || view.Explanation.Complete) {
						t.Fatal("failed telemetry validated an investigation response")
					}
					return result
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("investigation did not reach telemetry state %s", state)
		return phase8Reply{}
	}
	login := func() *http.Client {
		t.Helper()
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
		payload, err := json.Marshal(map[string]string{"username": "alice", "password": consolePassword})
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(15 * time.Second)
		for ctx.Err() == nil && time.Now().Before(deadline) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/v1/session", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
			reply, err := client.Do(req)
			if err == nil {
				reply.Body.Close()
				if reply.StatusCode != http.StatusNoContent {
					t.Fatalf("console authentication after restart: %d", reply.StatusCode)
				}
				return client
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatal("console did not restart with the expected credentials")
		return nil
	}
	warm := waitEvidence(client, "", "present")
	if warm.tag == "" {
		t.Fatal("healthy investigation has no validator")
	}
	docker("stop", database)
	waitEvidence(client, warm.tag, "unavailable")
	const lateSpan = "decaf00000000001"
	fixture := fmt.Sprintf(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":%q,"spanId":%q,"name":"chat","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000000000000010","attributes":[{"key":"causalatch.run_id","value":{"stringValue":%q}}]}]}]}]}`, run, lateSpan, run)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:24318/v1/traces", strings.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	accepted, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	accepted.Body.Close()
	if accepted.StatusCode != http.StatusOK {
		t.Fatal("durable writer did not acknowledge admission during outage", accepted.StatusCode)
	}
	docker("start", database)
	recovered := waitEvidence(client, warm.tag, "present")
	if !slices.ContainsFunc(recovered.investigation(t).Graph.Nodes, func(node replay.Node) bool { return strings.HasSuffix(node.ID, ":"+lateSpan) }) {
		t.Fatal("admitted outage span did not reach the recovered investigation")
	}
	t.Log("ClickHouse outage hid telemetry and ETags, retained runtime proof, and recovered a durably admitted span")

	// Rotate only the disposable ClickHouse credential. The bound file retains
	// its inode. The running console continues presenting the now-revoked value.
	usersPath := os.Getenv("CAUSALATCH_DURABLE_USERS_FILE")
	original, err := exec.CommandContext(ctx, "sudo", "cat", usersPath).Output()
	if err != nil {
		t.Fatal("could not read disposable ClickHouse users fixture")
	}
	rotated := []byte(rand.Text())
	oldHash, newHash := sha256.Sum256([]byte(password)), sha256.Sum256(rotated)
	oldDigest, newDigest := []byte(hex.EncodeToString(oldHash[:])), []byte(hex.EncodeToString(newHash[:]))
	if bytes.Count(original, oldDigest) != 1 {
		t.Fatal("disposable ClickHouse reader account could not be rotated independently")
	}
	rewrite := func(path string, content []byte) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "sudo", "tee", path)
		cmd.Stdin = bytes.NewReader(content)
		cmd.Stdout = io.Discard
		if err := cmd.Run(); err != nil {
			t.Fatal("could not update disposable credential fixture")
		}
	}
	rewrite(usersPath, bytes.Replace(original, oldDigest, newDigest, 1))
	docker("restart", database)
	deadline := time.Now().Add(20 * time.Second)
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, "docker", "exec", database, "clickhouse-client", "--query", "SELECT 1")
		if cmd.Run() == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ClickHouse did not restart after reader revocation")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if status, _, _ := readerQuery("spool_reader", password, "SELECT currentUser()"); status != 401 && status != 403 {
		t.Fatal("ClickHouse accepted the revoked credential", status)
	}
	waitEvidence(client, recovered.tag, "unavailable")
	if err := os.WriteFile(readerPath, nil, 0600); err != nil {
		t.Fatal("could not empty disposable reader secret")
	}
	docker("restart", console)
	deadline = time.Now().Add(10 * time.Second)
	for !bytes.Contains(docker("logs", "--tail", "20", console), []byte("invalid ClickHouse reader password file")) {
		if time.Now().After(deadline) {
			t.Fatal("console did not fail closed on an empty secret file")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := os.WriteFile(readerPath, rotated, 0600); err != nil {
		t.Fatal("could not mount rotated disposable reader secret")
	}
	docker("restart", console)
	client = login()
	waitEvidence(client, "", "present")
	if status, _, body := readerQuery("spool_reader", string(rotated), "SELECT currentUser()"); status != 200 || body != "spool_reader" {
		t.Fatal("rotated reader credential did not authenticate", status)
	}
	logs := docker("logs", console)
	if bytes.Contains(logs, []byte(password)) || bytes.Contains(logs, rotated) {
		t.Fatal("console logs disclosed a reader credential")
	}
	t.Log("revoked and missing reader credentials failed closed, and a console restart restored reads with the rotated identity")
}
