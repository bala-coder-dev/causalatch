package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestDeadlineAndTicketEvidence(t *testing.T) {
	for _, test := range []struct {
		name     string
		deadline time.Duration
		decision string
		version  int
		writes   int
	}{
		{"normal", 5 * time.Second, "allowed", 2, 1},
		{"tight", 800 * time.Millisecond, "denied", 1, 0},
		{"exact deadline", 1120 * time.Millisecond, "denied", 1, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := openStore(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			now := time.Unix(0, 0)
			clock := incidentClock{
				now:  func() time.Time { return now },
				wait: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil },
			}
			if err := runIncident(t.Context(), db, "run", test.deadline, clock); err != nil {
				t.Fatal(err)
			}
			if err := runIncident(t.Context(), db, "run", test.deadline, clock); err == nil {
				t.Fatal("duplicate run succeeded")
			}
			version, err := ticketVersion(db, "run")
			if err != nil || version != test.version {
				t.Fatalf("ticket version: %d, %v", version, err)
			}
			replay, err := snapshot(db, "run")
			if err != nil {
				t.Fatal(err)
			}
			var decision string
			dispatches, commits := 0, 0
			for _, event := range replay.Records {
				switch event.Kind {
				case "policy.evaluated":
					decision = event.Decision
				case "operation.dispatched":
					dispatches++
				case "mutation.committed":
					commits++
					if event.Version != version {
						t.Fatalf("commit evidence version: %d", event.Version)
					}
				}
			}
			if decision != test.decision || dispatches != test.writes || commits != test.writes {
				t.Fatalf("decision=%q dispatches=%d commits=%d", decision, dispatches, commits)
			}
		})
	}
}

func instantClock() incidentClock {
	now := time.Unix(0, 0)
	return incidentClock{now: func() time.Time { return now }, wait: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }}
}

func TestScenarioEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stages  string
		version int
	}{
		{"success", "mutation.requested operation.dispatched operation.executed mutation.committed mutation.verified incident.completed ", 2},
		{"exhausted", "incident.failed ", 1},
		{"tool-error", "mutation.requested operation.dispatched operation.executed incident.failed ", 1},
		{"commit-error", "mutation.requested operation.dispatched operation.executed mutation.rolled_back incident.failed ", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.db")
			db, err := openStore(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := simulate(t.Context(), db, "id", time.Minute, instantClock(), tc.name); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = openStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			replay, err := snapshot(db, "id")
			if err != nil || len(replay.Warnings) > 0 {
				t.Fatal(err, replay.Warnings)
			}
			var stages string
			retries := 0
			for _, row := range replay.Records {
				switch row.Kind {
				case "retry.scheduled":
					retries++
				case "operation.executed":
					if row.Failed != (tc.name == "tool-error") {
						t.Fatal("unexpected tool result")
					}
					fallthrough
				case "mutation.requested", "operation.dispatched", "mutation.committed", "mutation.verified", "mutation.rolled_back", "incident.completed", "incident.failed":
					stages += row.Kind + " "
				}
			}
			version, err := ticketVersion(db, "id")
			if err != nil || version != tc.version || stages != tc.stages || retries != 1 {
				t.Fatal(stages, version, retries, err)
			}
		})
	}
}

func TestConcurrentDelivery(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	results := make(chan error, 8)
	for range cap(results) {
		go func() { results <- runIncident(t.Context(), db, "same", time.Minute, instantClock()) }()
	}
	successes := 0
	for range cap(results) {
		if <-results == nil {
			successes++
		}
	}
	version, err := ticketVersion(db, "same")
	if successes != 1 || err != nil || version != 2 {
		t.Fatal(successes, version, err)
	}
}

func TestInterruptedRun(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := instantClock()
	clock.wait = func(context.Context, time.Duration) error { return context.Canceled }
	if !errors.Is(runIncident(t.Context(), db, "partial", time.Minute, clock), context.Canceled) {
		t.Fatal("lost cancellation")
	}
	replay, err := snapshot(db, "partial")
	if err != nil || replay.Records[len(replay.Records)-1].Kind != "incident.cancelled" {
		t.Fatal(err, replay)
	}
	version, err := ticketVersion(db, "partial")
	if err != nil || version != 1 {
		t.Fatal(err, version)
	}
}

func TestCancellationBeforeDurableTransitions(t *testing.T) {
	for _, afterAdmission := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		clock := instantClock()
		if afterAdmission {
			clock.wait = func(context.Context, time.Duration) error { cancel(); return nil }
		} else {
			now := clock.now
			clock.now = func() time.Time { cancel(); return now() }
		}
		db, err := openStore(filepath.Join(t.TempDir(), "cancel.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := runIncident(ctx, db, "run", time.Minute, clock); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		cancel()
		view, err := snapshot(db, "run")
		if afterAdmission {
			if err != nil || slices.ContainsFunc(view.Records, func(r Record) bool { return r.ID == "routing-finished" }) || view.Records[len(view.Records)-1].Kind != "incident.cancelled" {
				t.Fatalf("unexpected evidence after cancellation: %+v, %v", view, err)
			}
		} else if err == nil {
			t.Fatal("cancelled admission created a run")
		}
	}
}

func TestConflictingCommitRecordAbortsTicketUpdate(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "conflict.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := instantClock()
	wait := clock.wait
	clock.wait = func(ctx context.Context, delay time.Duration) error {
		if delay == 240*time.Millisecond {
			row := Record{ID: "write-commit", Run: "run", Kind: "operation.finished", At: clock.now().UnixMilli()}
			if err := db.Update(func(tx *bolt.Tx) error {
				if err := putRecord(tx, row); err != nil {
					return err
				}
				return putRecord(tx, row)
			}); err != nil {
				return err
			}
		}
		return wait(ctx, delay)
	}
	if err := runIncident(t.Context(), db, "run", time.Minute, clock); !errors.Is(err, errRecordConflict) {
		t.Fatalf("expected transaction conflict, got %v", err)
	}
	version, err := ticketVersion(db, "run")
	if err != nil || version != initialVersion {
		t.Fatalf("ticket changed without commit evidence: %d, %v", version, err)
	}
}
