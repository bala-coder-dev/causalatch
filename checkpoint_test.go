package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/storefence"
	"causalatch/internal/telemetry"
	bolt "go.etcd.io/bbolt"
)

const historicalConflictWarning = "Conflicting telemetry IDs were received. The first record was retained."

func TestCheckpointRejectsMalformedConflictMetadata(t *testing.T) {
	const orphan = "afffd234567890ab1234567890abcdef"
	var queries atomic.Int32
	warehouse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries.Add(1)
		if strings.HasPrefix(r.URL.Query().Get("query"), "SELECT count()") {
			_, _ = io.WriteString(w, "0\n")
			return
		}
		_, _ = io.WriteString(w, "e0239fcf-51eb-4bf4-8f5f-4361171881ef\n")
	}))
	defer warehouse.Close()
	tests := []struct {
		name   string
		change func(*bolt.Tx) error
	}{
		{"orphan scalar", func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte(orphan), []byte(historicalConflictWarning))
		}},
		{"orphan nested bucket", func(tx *bolt.Tx) error {
			_, err := tx.Bucket(conflictsBucket).CreateBucket([]byte(orphan))
			return err
		}},
		{"empty marker", func(tx *bolt.Tx) error { return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte{}) }},
		{"oversized marker", func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), bytes.Repeat([]byte{'a'}, maxConflictWarningBytes+1))
		}},
		{"invalid UTF-8 marker", func(tx *bolt.Tx) error { return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte{0xff}) }},
		{"embedded NUL marker", func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte("conflict\x00warning"))
		}},
		{"noncanonical key", func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte("not-a-run"), []byte(historicalConflictWarning))
		}},
		{"nested bucket on existing run", func(tx *bolt.Tx) error {
			_, err := tx.Bucket(conflictsBucket).CreateBucket([]byte(reconcileRun))
			return err
		}},
		{"scalar instead of records bucket", func(tx *bolt.Tx) error {
			if err := tx.Bucket(recordsBucket).Put([]byte(orphan), []byte("not a run bucket")); err != nil {
				return err
			}
			return tx.Bucket(conflictsBucket).Put([]byte(orphan), []byte(historicalConflictWarning))
		}},
		{"missing records bucket", func(tx *bolt.Tx) error {
			if err := tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte(historicalConflictWarning)); err != nil {
				return err
			}
			return tx.DeleteBucket(recordsBucket)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, runtime := reconciliationFixture(t, false, "")
			if err := db.Update(tc.change); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			spoolDir := filepath.Join(t.TempDir(), "spool")
			if err := os.Mkdir(spoolDir, 0700); err != nil {
				t.Fatal(err)
			}
			spool := filepath.Join(spoolDir, "telemetry.db")
			spoolDB, err := telemetry.OpenSpool(spool)
			if err != nil {
				t.Fatal(err)
			}
			if err := spoolDB.PrepareDelivery(t.Context(), telemetry.ClickHouse{URL: warehouse.URL, Client: warehouse.Client()}); err != nil {
				t.Fatal(err)
			}
			if err := spoolDB.Close(); err != nil {
				t.Fatal(err)
			}
			before := make(map[string][]byte)
			for _, path := range []string{runtime, spool} {
				if err := os.WriteFile(path+storefence.Suffix, []byte("checkpoint"), 0600); err != nil {
					t.Fatal(err)
				}
				before[path], err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			stage := t.TempDir()
			var output bytes.Buffer
			queryCount := queries.Load()
			err = checkpointFiles([]string{"-runtime", runtime, "-spool", spool, "-capture", stage}, bytes.NewReader(nil), &output)
			if !errors.Is(err, replay.ErrUnavailable) {
				t.Errorf("expected runtime storage rejection, got %v", err)
			}
			entries, listErr := os.ReadDir(stage)
			if listErr != nil || len(entries) != 0 || output.Len() != 0 {
				t.Errorf("failed capture left output: %d staged files, %d output bytes, directory error %v", len(entries), output.Len(), listErr)
			}
			if queries.Load() != queryCount {
				t.Error("failed capture queried the warehouse")
			}
			for path, original := range before {
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(original, after) {
					t.Fatal("failed capture modified source evidence", err)
				}
			}
		})
	}
}

func TestCheckpointRuntimeFixture(t *testing.T) {
	path := os.Getenv("CAUSALATCH_CHECKPOINT_RUNTIME")
	if path == "" {
		t.Skip("Compose fixture")
	}
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, run := range []string{reconcileRun, "afffd234567890ab1234567890abcdef"} {
		if err := runIncident(t.Context(), db, run, time.Minute, instantClock()); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(recordsBucket).Bucket([]byte(reconcileRun))
		if err := bucket.Delete([]byte(replay.VerificationRecordID)); err != nil {
			return err
		}
		if err := bucket.Delete([]byte("terminal")); err != nil {
			return err
		}
		return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte(historicalConflictWarning))
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckpointOrphanConflictFixture(t *testing.T) {
	path := os.Getenv("CAUSALATCH_CHECKPOINT_ORPHAN_RUNTIME")
	if path == "" {
		t.Skip("Compose fixture")
	}
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte(historicalConflictWarning))
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckpointRuntimeFence(t *testing.T) {
	db, path := reconciliationFixture(t, false, "")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+storefence.Suffix, []byte("checkpoint"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := reconcileExisting(t.Context(), path, reconcileRun, reconcileRequest); err == nil || result.Status != reconciliationUnknown {
		t.Fatal("fenced reconciliation was permitted", result, err)
	}
	if writable, err := openStore(path); err == nil {
		writable.Close()
		t.Fatal("fenced runtime was opened for writes")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("fenced runtime bytes changed", err)
	}
}

func TestCheckpointRestoredRuntime(t *testing.T) {
	path := os.Getenv("CAUSALATCH_RESTORED_RUNTIME")
	if path == "" {
		t.Skip("Compose fixture")
	}
	db, err := openCheckpointDB(path)
	if err != nil {
		t.Fatal(err)
	}
	view, err := snapshot(db, reconcileRun)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(view.Warnings, historicalConflictWarning) {
		t.Fatal("restore changed the legacy conflict warning", view.Warnings)
	}
	t.Log("valid legacy conflict warning restored byte for byte")
	engine := replay.Engine{Runtime: incidentReader{path: path}}
	for run, outcome := range map[string]string{reconcileRun: "UNKNOWN", "afffd234567890ab1234567890abcdef": "COMMITTED"} {
		result, err := engine.Replay(context.Background(), run)
		if err != nil || result.TicketVersion == nil || *result.TicketVersion != 2 {
			t.Fatalf("restored ticket version for %s: %v", run, err)
		}
		assertPhase8Mutation(t, result, outcome)
		runtime, err := (incidentReader{path: path}).Incident(t.Context(), run)
		if err != nil {
			t.Fatal(err)
		}
		dispatches := 0
		for _, record := range runtime.Records {
			if record.Kind == "operation.dispatched" {
				dispatches++
			}
		}
		if dispatches != 1 {
			t.Fatal("restore changed dispatch evidence")
		}
	}
}

func TestStrictRuntimeConsumersShareFormatWithoutPromotingUnknown(t *testing.T) {
	tests := []struct {
		name   string
		change func(*bolt.Tx) error
		want   error
	}{
		{"missing legacy runs bucket", func(tx *bolt.Tx) error { return tx.DeleteBucket(runsBucket) }, replay.ErrUnavailable},
		{"malformed ticket", func(tx *bolt.Tx) error { return tx.Bucket(ticketsBucket).Put([]byte(reconcileRun), []byte{1, 2}) }, replay.ErrUnavailable},
		{"missing ticket", func(tx *bolt.Tx) error { return tx.Bucket(ticketsBucket).Delete([]byte(reconcileRun)) }, nil},
		{"valid conflict warning", func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte(historicalConflictWarning))
		}, nil},
		{"maximum size conflict warning", func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), bytes.Repeat([]byte{'a'}, maxConflictWarningBytes))
		}, nil},
		{"malformed conflict warning", func(tx *bolt.Tx) error {
			return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte{0xff})
		}, replay.ErrUnavailable},
		{"contradictory version", func(tx *bolt.Tx) error { return tx.Bucket(ticketsBucket).Put([]byte(reconcileRun), []byte{9}) }, nil},
		{"record identity mismatch", func(tx *bolt.Tx) error {
			b := tx.Bucket(recordsBucket).Bucket([]byte(reconcileRun))
			return b.Put([]byte("zzz"), []byte(`{"id":"other","run":"`+reconcileRun+`"}`))
		}, replay.ErrUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, path := reconciliationFixture(t, false, "")
			if err := db.Update(tc.change); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			db, err = openCheckpointDB(path)
			if err != nil {
				t.Fatal(err)
			}
			err = db.View(func(tx *bolt.Tx) error {
				if err := validateCheckpointRuntime(tx); err != nil {
					return err
				}
				return writeCheckpointBolt(tx, "", "")
			})
			if closeErr := db.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("checkpoint error %v, want %v", err, tc.want)
			}
			result, err := reconcileExisting(t.Context(), path, reconcileRun, reconcileRequest)
			if !errors.Is(err, tc.want) || result.Status != reconciliationUnknown {
				t.Fatalf("reconciliation=%+v error=%v, want UNKNOWN and %v", result, err, tc.want)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("checkpoint or reconciliation changed the file", err)
			}
		})
	}
}
