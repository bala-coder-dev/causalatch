package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"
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
