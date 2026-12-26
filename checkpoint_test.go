package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/storefence"
	bolt "go.etcd.io/bbolt"
)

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
		return bucket.Delete([]byte("terminal"))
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
