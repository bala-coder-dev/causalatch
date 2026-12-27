package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
	bolt "go.etcd.io/bbolt"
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

func TestInvestigationRuntimeStoreUnavailable(t *testing.T) {
	const run = "938123b983c82e9ba30582bf1500a91e"
	const other = "138123b983c82e9ba30582bf1500a91e"
	var queries atomic.Int32
	warehouse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries.Add(1)
		if r.URL.Query().Get("param_id") != run {
			w.Header().Set("X-ClickHouse-Summary", `{"result_rows":"0"}`)
			return
		}
		w.Header().Set("X-ClickHouse-Summary", `{"result_rows":"1"}`)
		_, _ = io.WriteString(w, run+"\t0000000000000001\t\t\tchat\t10\t20\t0\t\n")
	}))
	defer warehouse.Close()
	path := filepath.Join(t.TempDir(), "runtime.db")
	reader := telemetry.Reader{ClickHouse: telemetry.ClickHouse{URL: warehouse.URL, Client: warehouse.Client()}}
	api := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}, Telemetry: reader}.Handler())
	defer api.Close()
	list, detail := api.URL+"/api/v1/incidents", api.URL+"/api/v1/incidents/"+run
	checkUnavailable := func(endpoint, tag string) {
		t.Helper()
		before := queries.Load()
		res := getPhase8(t, api.Client(), endpoint, tag, http.StatusServiceUnavailable)
		if res.tag != "" || string(res.body) != "{\"error\":\"evidence unavailable\"}\n" || queries.Load() != before {
			t.Fatalf("unexpected unavailable response: %+v", res)
		}
	}
	checkUnavailable(detail, "")
	checkUnavailable(list, "")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("API created a missing database: %v", err)
	}
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	warm := getPhase8(t, api.Client(), detail, "", http.StatusOK)
	if warm.tag == "" || warm.investigation(t).Explanation.TelemetryEvidence != "present" || warm.investigation(t).Explanation.RuntimeEvidence != "missing" {
		t.Fatal("expected a valid telemetry-only view", warm.tag, string(warm.body))
	}
	if same := getPhase8(t, api.Client(), detail, warm.tag, http.StatusNotModified); same.tag != warm.tag || len(same.body) != 0 {
		t.Fatal("matching conditional read changed", same)
	}
	if stale := getPhase8(t, api.Client(), detail, `"stale"`, http.StatusOK); stale.tag != warm.tag || !bytes.Equal(stale.body, warm.body) {
		t.Fatal("stale conditional read did not return the full view", stale)
	}
	if absent := getPhase8(t, api.Client(), list+"/"+other, "*", http.StatusNotFound); absent.tag != "" || string(absent.body) != "{\"error\":\"incident not found\"}\n" {
		t.Fatal("missing incident in a healthy store changed", absent)
	}
	if err := os.Rename(path, path+".held"); err != nil {
		t.Fatal(err)
	}
	checkUnavailable(detail, warm.tag)
	checkUnavailable(detail, "")
	checkUnavailable(list, "")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("API recreated a disappeared database: %v", err)
	}
	if err := os.Rename(path+".held", path); err != nil {
		t.Fatal(err)
	}
	if recovered := getPhase8(t, api.Client(), detail, warm.tag, http.StatusNotModified); recovered.tag != warm.tag || len(recovered.body) != 0 {
		t.Fatal("conditional read after store recovery changed", recovered)
	}
	if recovered := getPhase8(t, api.Client(), detail, "", http.StatusOK); recovered.tag != warm.tag || !bytes.Equal(recovered.body, warm.body) {
		t.Fatal("store recovery changed the healthy view", recovered)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatal("read path modified the database", err)
	}
	// A valid bbolt file with no authoritative schema is also unavailable.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	empty, err := bolt.Open(path, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	checkUnavailable(detail, warm.tag)
	checkUnavailable(list, "")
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

func TestInvestigationStructuralFailuresNeverReachWarehouse(t *testing.T) {
	const run = "938123b983c82e9ba30582bf1500a91e"
	var queries atomic.Int32
	warehouse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		queries.Add(1)
		w.Header().Set("X-ClickHouse-Summary", `{"result_rows":"0"}`)
	}))
	defer warehouse.Close()
	changes := []struct {
		name        string
		listFailure bool
		apply       func(*bolt.Tx) error
	}{
		{"scalar-run", true, func(tx *bolt.Tx) error {
			b := tx.Bucket(recordsBucket)
			if err := b.DeleteBucket([]byte(run)); err != nil {
				return err
			}
			return b.Put([]byte(run), []byte("scalar"))
		}},
		{"malformed-ticket", false, func(tx *bolt.Tx) error {
			return tx.Bucket(ticketsBucket).Put([]byte(run), []byte{})
		}},
		{"orphan-ticket", false, func(tx *bolt.Tx) error {
			return tx.Bucket(recordsBucket).DeleteBucket([]byte(run))
		}},
		{"malformed-conflict", false, func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte(run), []byte{0xff})
		}},
		{"oversized-conflict", false, func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte(run), bytes.Repeat([]byte{'a'}, maxConflictWarningBytes+1))
		}},
		{"bad-late-record", false, func(tx *bolt.Tx) error {
			_, err := tx.Bucket(recordsBucket).Bucket([]byte(run)).CreateBucket([]byte("zzz"))
			return err
		}},
	}
	for _, tc := range changes {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runtime.db")
			db, err := openStore(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := runIncident(t.Context(), db, run, time.Minute, instantClock()); err != nil {
				t.Fatal(err)
			}
			if err := db.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket(runsBucket) }); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			runtime := incidentReader{path}
			reader := telemetry.Reader{ClickHouse: telemetry.ClickHouse{URL: warehouse.URL, Client: warehouse.Client()}}
			server := httptest.NewServer(replay.Engine{Runtime: runtime, Telemetry: reader}.Handler())
			defer server.Close()
			list := server.URL + "/api/v1/incidents"
			detail := list + "/" + run
			warm := getPhase8(t, server.Client(), detail, "", http.StatusOK)
			if warm.tag == "" {
				t.Fatal("legacy store did not produce a validator")
			}
			getPhase8(t, server.Client(), detail, warm.tag, http.StatusNotModified)
			db, err = bolt.Open(path, 0600, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Update(tc.apply); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			count := queries.Load()
			for _, tag := range []string{"", warm.tag} {
				res := getPhase8(t, server.Client(), detail, tag, http.StatusServiceUnavailable)
				if res.tag != "" || string(res.body) != "{\"error\":\"evidence unavailable\"}\n" {
					t.Fatal("structural failure was exposed as valid evidence", res)
				}
			}
			if got, err := runtime.Incident(t.Context(), run); !errors.Is(err, replay.ErrUnavailable) || len(got.Records) != 0 || got.TicketVersion != nil {
				t.Fatal("partial detail escaped", got, err)
			}
			if tc.listFailure {
				res := getPhase8(t, server.Client(), list, "", http.StatusServiceUnavailable)
				page, err := runtime.RunPage(t.Context(), "", 100)
				if res.tag != "" || !errors.Is(err, replay.ErrUnavailable) || len(page.IDs) != 0 {
					t.Fatal("partial list escaped", page, err)
				}
			}
			if queries.Load() != count {
				t.Fatal("structural failure reached ClickHouse")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("failed read changed runtime file", err)
			}
		})
	}
}
