package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestPhase5BoltWriterLockReleasesForReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	run := "fedcba98765432100123456789abcdef"
	if err := runIncident(t.Context(), db, run, time.Minute, instantClock()); err != nil {
		t.Fatal(err)
	}
	reader := incidentReader{path}
	_, err = reader.Incident(t.Context(), run)
	if !errors.Is(err, bolt.ErrTimeout) {
		t.Fatalf("expected bounded read lock timeout, got %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := reader.Incident(t.Context(), run)
	if err != nil || got.TicketVersion == nil || *got.TicketVersion != 2 {
		t.Fatalf("reopened evidence version: %v, %v", got.TicketVersion, err)
	}
}
