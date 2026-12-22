package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
)

func TestSavedIncidentReplay(t *testing.T) {
	for _, test := range []struct {
		name, scenario, outcome string
		deadline                time.Duration
		version                 int
	}{
		{"normal", "success", "COMMITTED", time.Minute, 2},
		{"tight", "success", "REJECTED_BEFORE_DISPATCH", 800 * time.Millisecond, 1},
		{"exhausted", "exhausted", "", time.Minute, 1},
		{"tool failure", "tool-error", "EXECUTION_FAILED", time.Minute, 1},
		{"rollback", "commit-error", "ROLLED_BACK", time.Minute, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := "938123b983c82e9ba30582bf1500a91e"
			path := filepath.Join(t.TempDir(), "runs.db")
			db, err := openStore(path)
			if err != nil {
				t.Fatal(err)
			}
			err = simulate(t.Context(), db, run, test.deadline, instantClock(), test.scenario)
			closeErr := db.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			reader := incidentReader{path}
			ids, err := reader.RunIDs(t.Context(), "", 2)
			if err != nil || !slices.Equal(ids, []string{run}) {
				t.Fatal(ids, err)
			}
			ids, err = reader.RunIDs(t.Context(), run, 2)
			if err != nil || len(ids) != 0 {
				t.Fatal(ids, err)
			}
			result, err := (replay.Engine{Runtime: reader}).Replay(t.Context(), run)
			if err != nil || result.TicketVersion == nil || *result.TicketVersion != test.version {
				t.Fatal("unexpected ticket version", err)
			}
			mutations := result.Explanation.Mutations
			if test.outcome == "" {
				if len(mutations) != 0 || result.Explanation.Outcome != "incident.failed" {
					t.Fatal(result.Explanation)
				}
			} else if len(mutations) != 1 || mutations[0].Outcome != test.outcome || mutations[0].Verified != (test.version == 2) {
				t.Fatal(mutations)
			}
		})
	}
}

func TestComposeInvestigation(t *testing.T) {
	if os.Getenv("CAUSALATCH_INTEGRATION") != "1" {
		t.Skip("set CAUSALATCH_INTEGRATION=1 with Compose running")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "replay.db")
	command := exec.CommandContext(ctx, "go", "run", ".", "-telemetry", "http", "-db", path)
	command.Env = append(os.Environ(), "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://127.0.0.1:4318/v1/traces")
	output, err := command.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			t.Log(string(exit.Stderr))
		}
		t.Fatal(err)
	}
	var saved struct{ Replay Snapshot }
	if err := json.Unmarshal(output, &saved); err != nil {
		t.Fatal(err)
	}
	reader := telemetry.Reader{ClickHouse: telemetry.ClickHouse{
		URL: "http://127.0.0.1:8123/", User: "default", Client: &http.Client{Timeout: 3 * time.Second},
	}}
	var spans []replay.Span
	for {
		spans, err = reader.ByRun(ctx, saved.Replay.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(spans) > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("missing traces")
		case <-time.After(100 * time.Millisecond):
		}
	}
	all, err := reader.ByTrace(ctx, spans[0].TraceID)
	if err != nil || len(all) != len(spans) {
		t.Fatal("trace lookup disagrees with run lookup", len(all), len(spans), err)
	}

	engine := replay.Engine{Runtime: incidentReader{path}, Telemetry: reader}
	pathURL := "/api/v1/incidents/" + saved.Replay.ID
	server := httptest.NewServer(engine.Handler())
	defer server.Close()
	fetch := func() []byte {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+pathURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != 200 {
			t.Fatal(response.StatusCode, string(body), err)
		}
		return body
	}
	first := fetch()
	var result replay.Investigation
	if err := json.Unmarshal(first, &result); err != nil {
		t.Fatal(err)
	}
	mutations := result.Explanation.Mutations
	if len(mutations) != 1 || mutations[0].Outcome != "COMMITTED" || !mutations[0].Verified || result.Explanation.TelemetryEvidence != "present" {
		t.Fatal(result.Explanation)
	}
	counts := map[string]int{}
	for _, edge := range result.Graph.Edges {
		counts[edge.Kind]++
	}
	for _, kind := range []string{"runtime_parent", "runtime_wait", "span_parent", "span_link", "correlation", "mutation_evidence"} {
		if counts[kind] == 0 {
			t.Fatal("missing graph edge type", kind)
		}
	}
	if string(first) != string(fetch()) {
		t.Fatal("replay reordered identical snapshots")
	}
}
