package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
)

func TestPhase5DatabaseRestart(t *testing.T) {
	if os.Getenv("CAUSALATCH_PERF_RESTART") != "1" {
		t.Skip("explicit restart test on isolated performance stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	const name = "causalatch-perf-clickhouse-1"
	docker := func(ctx context.Context, args ...string) string {
		t.Helper()
		output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", args[0], err, output)
		}
		return strings.TrimSpace(string(output))
	}
	labels := docker(ctx, "inspect", "--format", `{{index .Config.Labels "com.docker.compose.project"}}/{{index .Config.Labels "com.docker.compose.service"}}`, name)
	if labels != "causalatch-perf/clickhouse" {
		t.Fatal("restart requires isolated performance database")
	}
	path := filepath.Join(t.TempDir(), "runtime.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	run, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-2 * time.Second)
	clock := incidentClock{now: func() time.Time { return now }, wait: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }}
	if err := runIncident(ctx, db, run, time.Minute, clock); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	traceID, _ := hex.DecodeString(run)
	perfIngest(t, ctx, client, traceID, 24)
	engine := replay.Engine{Runtime: incidentReader{path}, Telemetry: telemetry.Reader{ClickHouse: telemetry.ClickHouse{URL: perfClickHouse, User: "default", Client: client}}}
	server := httptest.NewServer(engine.Handler())
	defer server.Close()

	endpoint := server.URL + "/api/v1/incidents/" + run
	fetch := func(wantTelemetry, validator string) ([]byte, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		if validator != "" {
			req.Header.Set("If-None-Match", validator)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		var result replay.Investigation
		if err != nil || response.StatusCode != 200 || json.Unmarshal(data, &result) != nil {
			t.Fatal(response.StatusCode, err)
		}
		if result.Explanation.TelemetryEvidence != wantTelemetry {
			t.Fatalf("wanted %s, got %s", wantTelemetry, result.Explanation.TelemetryEvidence)
		}
		if wantTelemetry == "unavailable" && result.Explanation.Complete {
			t.Fatal("telemetry outage incorrectly marked as complete")
		}
		if len(result.Explanation.Mutations) != 1 || !result.Explanation.Mutations[0].Verified || result.Explanation.Mutations[0].Outcome != "COMMITTED" {
			t.Fatal("lost authoritative verified commit")
		}
		return data, response.Header.Get("ETag")
	}
	before, beforeTag := fetch("present", "")
	stopped := false
	defer func() {
		if stopped {
			restart, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, _ = exec.CommandContext(restart, "docker", "start", name).CombinedOutput()
		}
	}()
	docker(ctx, "stop", "--time", "5", name)
	stopped = true
	_, outageTag := fetch("unavailable", beforeTag)
	docker(ctx, "start", name)
	stopped = false
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, perfClickHouse+"ping", nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(request)
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("database did not restart")
		case <-time.After(200 * time.Millisecond):
		}
	}
	after, afterTag := fetch("present", outageTag)
	if string(before) != string(after) || beforeTag == "" || beforeTag != afterTag {
		t.Fatal("restart changed deterministic replay")
	}
	if _, size := requestAPI(t, ctx, client, endpoint, beforeTag, http.StatusNotModified); size != 0 {
		t.Fatal("unchanged poll returned a response body")
	}
}
