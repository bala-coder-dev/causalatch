package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

const reconcileRun = "fecba234567890ab1234567890abcdef"
const reconcileRequest = "write-request"

func reconciliationFixture(t testing.TB, verified bool, terminal string) (*bolt.DB, string) {
	t.Helper()
	return reconciliationFixtureForRun(t, reconcileRun, verified, terminal)
}

func reconciliationFixtureForRun(t testing.TB, run string, verified bool, terminal string) (*bolt.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runtime.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := runIncident(t.Context(), db, run, time.Minute, instantClock()); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(recordsBucket).Bucket([]byte(run))
		if !verified {
			if err := b.Delete([]byte(replay.VerificationRecordID)); err != nil {
				return err
			}
		}
		if terminal == "" {
			return b.Delete([]byte("terminal"))
		}
		if terminal != "incident.completed" {
			var row Record
			if err := json.Unmarshal(b.Get([]byte("terminal")), &row); err != nil {
				return err
			}
			row.Kind = terminal
			row.Failed = terminal == "incident.failed" || terminal == "incident.cancelled"
			raw, err := json.Marshal(row)
			if err != nil {
				return err
			}
			return b.Put([]byte(row.ID), raw)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func reconciliationRecords(t *testing.T, db *bolt.DB) (map[string][]byte, []byte) {
	t.Helper()
	rows := map[string][]byte{}
	var ticket []byte
	if err := db.View(func(tx *bolt.Tx) error {
		ticket = bytes.Clone(tx.Bucket(ticketsBucket).Get([]byte(reconcileRun)))
		return tx.Bucket(recordsBucket).Bucket([]byte(reconcileRun)).ForEach(func(key, raw []byte) error {
			rows[string(key)] = bytes.Clone(raw)
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	return rows, ticket
}

func alterReconciliationFixture(t *testing.T, db *bolt.DB, edit func(*bolt.Tx, *bolt.Bucket) error) {
	t.Helper()
	if err := db.Update(func(tx *bolt.Tx) error {
		return edit(tx, tx.Bucket(recordsBucket).Bucket([]byte(reconcileRun)))
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReconciliationProofMatrix(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal string
		verified bool
		want     string
		edit     func(*bolt.Tx, *bolt.Bucket) error
	}{
		{name: "missing verification and terminal", want: reconciliationVerified},
		{name: "failed terminal", terminal: "incident.failed", want: reconciliationVerified},
		{name: "cancelled terminal", terminal: "incident.cancelled", want: reconciliationVerified},
		{name: "completed without verification", terminal: "incident.completed", want: reconciliationUnknown},
		{name: "denied terminal", terminal: "incident.denied", want: reconciliationUnknown},
		{name: "already verified", terminal: "incident.completed", verified: true, want: reconciliationAlreadyVerified},
		{name: "contradictory ticket version", want: reconciliationUnknown, edit: func(tx *bolt.Tx, _ *bolt.Bucket) error {
			return tx.Bucket(ticketsBucket).Put([]byte(reconcileRun), []byte{3})
		}},
		{name: "missing ticket version", want: reconciliationUnknown, edit: func(tx *bolt.Tx, _ *bolt.Bucket) error {
			return tx.Bucket(ticketsBucket).Delete([]byte(reconcileRun))
		}},
		{name: "missing durable commit", want: reconciliationUnknown, edit: func(_ *bolt.Tx, b *bolt.Bucket) error {
			return b.Delete([]byte("write-commit"))
		}},
		{name: "missing dispatch", want: reconciliationUnknown, edit: func(_ *bolt.Tx, b *bolt.Bucket) error {
			return b.Delete([]byte("write-dispatch"))
		}},
		{name: "occupied canonical key", want: reconciliationUnknown, edit: func(tx *bolt.Tx, _ *bolt.Bucket) error {
			return putRecord(tx, Record{Run: reconcileRun, ID: replay.VerificationRecordID, Kind: "operation.finished"})
		}},
		{name: "noncanonical verification", want: reconciliationUnknown, edit: func(tx *bolt.Tx, _ *bolt.Bucket) error {
			return putRecord(tx, Record{Run: reconcileRun, ID: "alias", Kind: "mutation.verified", Parent: "write-commit",
				Resource: ticketReference, Operation: "assign-ticket", Version: 2, Sequence: 100, At: 100})
		}},
		{name: "malformed canonical verification", want: reconciliationUnknown, edit: func(tx *bolt.Tx, _ *bolt.Bucket) error {
			return putRecord(tx, Record{Run: reconcileRun, ID: replay.VerificationRecordID, Kind: "mutation.verified", Parent: "write-commit",
				Resource: ticketReference, Operation: "assign-ticket", Version: 3, Sequence: 100, At: 100})
		}},
		{name: "conflicting terminal", terminal: "incident.failed", want: reconciliationUnknown, edit: func(tx *bolt.Tx, _ *bolt.Bucket) error {
			return putRecord(tx, Record{Run: reconcileRun, ID: "other-terminal", Kind: "incident.completed"})
		}},
		{name: "runtime conflict", want: reconciliationUnknown, edit: func(tx *bolt.Tx, _ *bolt.Bucket) error {
			return tx.Bucket(conflictsBucket).Put([]byte(reconcileRun), []byte("conflict"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, path := reconciliationFixture(t, tc.verified, tc.terminal)
			if tc.edit != nil {
				alterReconciliationFixture(t, db, tc.edit)
			}
			before, ticket := reconciliationRecords(t, db)
			got, err := reconcileMutation(t.Context(), db, reconcileRun, reconcileRequest, time.Now)
			if err != nil || got.Status != tc.want {
				t.Fatalf("result=%+v err=%v", got, err)
			}
			after, next := reconciliationRecords(t, db)
			verified := tc.want != reconciliationUnknown
			if tc.want == reconciliationVerified {
				if _, ok := after[replay.VerificationRecordID]; !ok {
					t.Fatal("missing canonical verification")
				}
				delete(after, replay.VerificationRecordID)
			}
			if !reflect.DeepEqual(before, after) || !bytes.Equal(ticket, next) {
				t.Fatal("reconciliation changed existing records or ticket state")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			var want = "UNKNOWN"
			if verified {
				want = "COMMITTED"
			}
			view, err := (replay.Engine{Runtime: incidentReader{path}}).Replay(t.Context(), reconcileRun)
			if err != nil {
				t.Fatal(err)
			}
			assertPhase8Mutation(t, view, want)
		})
	}
}

func TestReconciliationConcurrentAttempts(t *testing.T) {
	db, _ := reconciliationFixture(t, false, "")
	before, ticket := reconciliationRecords(t, db)
	const attempts = 16
	var group sync.WaitGroup
	results := make(chan string, attempts)
	for range attempts {
		group.Go(func() {
			got, err := reconcileMutation(t.Context(), db, reconcileRun, reconcileRequest, time.Now)
			if err != nil {
				t.Error(err)
			}
			results <- got.Status
		})
	}
	group.Wait()
	close(results)
	counts := map[string]int{}
	for status := range results {
		counts[status]++
	}
	if counts[reconciliationVerified] != 1 || counts[reconciliationAlreadyVerified] != attempts-1 {
		t.Fatal(counts)
	}
	after, next := reconciliationRecords(t, db)
	if len(after) != len(before)+1 || !bytes.Equal(next, ticket) {
		t.Fatal("concurrent repair changed ticket or wrote multiple records")
	}
	delete(after, replay.VerificationRecordID)
	if !reflect.DeepEqual(after, before) {
		t.Fatal("concurrent repair modified original evidence")
	}
}

func TestReconciliationPreservesReplayBudgets(t *testing.T) {
	for _, budget := range []string{"records", "bytes", "dependencies"} {
		t.Run(budget, func(t *testing.T) {
			db, _ := reconciliationFixture(t, false, "")
			alterReconciliationFixture(t, db, func(tx *bolt.Tx, bucket *bolt.Bucket) error {
				switch budget {
				case "records":
					return fillReconciliationRun(tx, bucket, replay.MaxEvidence)
				case "bytes":
					row := Record{Run: reconcileRun, ID: "fill", Kind: "operation.finished"}
					base, err := json.Marshal(row)
					if err != nil {
						return err
					}
					remaining := runtimeEvidenceBytes - len(base)
					if err := bucket.ForEach(func(_, raw []byte) error { remaining -= len(raw); return nil }); err != nil {
						return err
					}
					row.Label = strings.Repeat("x", remaining)
					return putRecord(tx, row)
				default:
					waits := make([]string, replay.MaxDependencies+1)
					for i := range waits {
						waits[i] = "lookup-1"
					}
					return putRecord(tx, Record{Run: reconcileRun, ID: "fill", Kind: "operation.finished", WaitFor: waits})
				}
			})
			result, err := reconcileMutation(t.Context(), db, reconcileRun, reconcileRequest, time.Now)
			if err != nil || result.Status != reconciliationUnknown || result.Reason != "evidence_capacity" {
				t.Fatalf("reconciliation must leave space for replay: %+v %v", result, err)
			}
			if err := db.View(func(tx *bolt.Tx) error {
				if tx.Bucket(recordsBucket).Bucket([]byte(reconcileRun)).Get([]byte(replay.VerificationRecordID)) != nil {
					t.Fatal("reconciliation exceeded evidence budget")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func fillReconciliationRun(tx *bolt.Tx, bucket *bolt.Bucket, count int) error {
	for i := bucket.Stats().KeyN; i < count; i++ {
		row := Record{Run: reconcileRun, ID: fmt.Sprintf("fixture-%06d", i), Kind: "operation.finished", Sequence: i + 100}
		if err := putRecord(tx, row); err != nil {
			return err
		}
	}
	return nil
}
