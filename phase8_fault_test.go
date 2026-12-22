package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
	bolt "go.etcd.io/bbolt"
)

func seedPhase8Runtime(t *testing.T, path, id string) {
	t.Helper()
	if err := writePhase8Runtime(t.Context(), path, id); err != nil {
		t.Fatal(err)
	}
}

func TestPhase8VerificationConflictAndConcurrentRetries(t *testing.T) {
	const run = "2ab8e890672847d5b6629f0974ce2a47"
	path := filepath.Join(t.TempDir(), "retry.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := instantClock()
	wait := clock.wait
	clock.wait = func(ctx context.Context, delay time.Duration) error {
		if delay == 240*time.Millisecond {
			if err := db.Update(func(tx *bolt.Tx) error {
				return putRecord(tx, Record{Run: run, ID: "verified", Kind: "operation.finished", At: clock.now().UnixMilli()})
			}); err != nil {
				return err
			}
		}
		return wait(ctx, delay)
	}
	if err := runIncident(t.Context(), db, run, time.Minute, clock); !errors.Is(err, errRecordConflict) {
		t.Fatalf("expected a failed verification write, got %v", err)
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			if err := runIncident(t.Context(), db, run, time.Minute, instantClock()); err == nil {
				t.Error("retry reopened a previously admitted run")
			}
		})
	}
	group.Wait()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := (replay.Engine{Runtime: incidentReader{path}}).Replay(t.Context(), run)
	if err != nil || result.TicketVersion == nil || *result.TicketVersion != 2 || result.Explanation.Complete {
		t.Fatalf("retry or verification failure changed durable state: %+v, %v", result, err)
	}
	assertPhase8Mutation(t, result, "UNKNOWN")
}

func writePhase8Runtime(ctx context.Context, path, id string) error {
	db, err := openStore(path)
	if err != nil {
		return err
	}
	err = runIncident(ctx, db, id, time.Minute, instantClock())
	return errors.Join(err, db.Close())
}

type phase8Reply struct {
	status int
	tag    string
	body   []byte
}

func fetchPhase8(ctx context.Context, client *http.Client, endpoint, tag string) (phase8Reply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return phase8Reply{}, err
	}
	if tag != "" {
		req.Header.Set("If-None-Match", tag)
	}
	res, err := client.Do(req)
	if err != nil {
		return phase8Reply{}, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return phase8Reply{res.StatusCode, res.Header.Get("ETag"), body}, err
}

func getPhase8(t *testing.T, client *http.Client, endpoint, tag string, status int) phase8Reply {
	t.Helper()
	res, err := fetchPhase8(t.Context(), client, endpoint, tag)
	if err != nil || res.status != status {
		t.Fatalf("want status %d, got %d, error %v, body %s", status, res.status, err, res.body)
	}
	return res
}

func (r phase8Reply) investigation(t *testing.T) replay.Investigation {
	t.Helper()
	var data replay.Investigation
	if err := json.Unmarshal(r.body, &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func assertPhase8Mutation(t *testing.T, result replay.Investigation, want string) {
	t.Helper()
	mutations := result.Explanation.Mutations
	if want == "" {
		if len(mutations) != 0 || result.Explanation.Outcome != "UNKNOWN" {
			t.Fatalf("unexpected mutation without authoritative evidence: %+v", result.Explanation)
		}
		return
	}
	if len(mutations) != 1 || mutations[0].Outcome != want || mutations[0].Verified != (want == "COMMITTED") {
		t.Fatalf("want %s, got %+v", want, mutations)
	}
}

func TestPhase8PartialReadAndBboltLockNeverRevalidate(t *testing.T) {
	const run = "1ab8e890672847d5b6629f0974ce2a47"
	row := func(id string) string { return fmt.Sprintf("%s\t%s\t\t\tchat\t10\t20\t0\t\n", run, id) }
	first := row("0000000000000001")
	full := first + row("0000000000000002")
	var mode atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-ClickHouse-Summary", `{"result_rows":"2"}`)
		switch mode.Load() {
		case 1:
			// Valid HTTP and a complete TSV row, but a missing result suffix.
			_, _ = io.WriteString(w, first)
		case 2:
			// The connection closes before its declared HTTP length.
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			_, _ = io.WriteString(w, first)
		default:
			_, _ = io.WriteString(w, full)
		}
	}))
	defer upstream.Close()
	path := filepath.Join(t.TempDir(), "fault.db")
	seedPhase8Runtime(t, path, run)
	reader := telemetry.Reader{ClickHouse: telemetry.ClickHouse{URL: upstream.URL, Client: upstream.Client()}}
	server := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}, Telemetry: reader}.Handler())
	defer server.Close()
	client := server.Client()
	endpoint := server.URL + "/api/v1/incidents/" + run
	warm := getPhase8(t, client, endpoint, "", 200)
	if warm.tag == "" {
		t.Fatal("missing healthy validator")
	}
	for _, fault := range []int32{1, 2} {
		mode.Store(fault)
		for _, validator := range []string{warm.tag, "*"} {
			failed := getPhase8(t, client, endpoint, validator, 200)
			view := failed.investigation(t)
			if failed.tag != "" || view.Explanation.TelemetryEvidence != "unavailable" || view.Explanation.Complete {
				t.Fatal("partial telemetry revalidated or appeared complete")
			}
			for _, node := range view.Graph.Nodes {
				if node.Source == "otel" {
					t.Fatal("partial database rows reached replay")
				}
			}
			assertPhase8Mutation(t, view, "COMMITTED")
		}
	}
	mode.Store(0)
	writer, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	locked := getPhase8(t, client, endpoint, warm.tag, 503)
	if locked.tag != "" {
		t.Fatal("locked runtime returned a validator")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			got, err := fetchPhase8(t.Context(), client, endpoint, warm.tag)
			if err != nil || got.status != 304 || got.tag != warm.tag || len(got.body) != 0 {
				t.Errorf("conditional retry after recovery: status %d, error %v", got.status, err)
			}
		})
	}
	readers.Wait()
	if recovered := getPhase8(t, client, endpoint, "", 200); !bytes.Equal(recovered.body, warm.body) || recovered.tag != warm.tag {
		t.Fatal("recovery changed bytes or validator")
	}
}
