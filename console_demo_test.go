package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
