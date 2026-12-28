package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

func TestBenchmarkInventoryReconciliationFixtures(t *testing.T) {
	for _, test := range reconciliationBenchmarkCases {
		t.Run(test.name, func(t *testing.T) {
			db, path := test.fixture(t)
			if db.NoSync {
				t.Fatal("benchmark requires synchronous bbolt commits")
			}
			before, ticket := reconciliationRecords(t, db)
			initial := benchmarkFixtureIdentity(t, before, ticket)
			wantCounts := map[string]int{"first-verification": 18, "already-verified": 20, "unknown": 19, "near-record-limit": 19999}
			if len(before) != wantCounts[test.name] || len(ticket) != 1 || ticket[0] != 2 {
				t.Fatalf("unexpected fixture: %d records, ticket %v", len(before), ticket)
			}
			for id, kind := range map[string]string{
				"write-request": "mutation.requested", "write-decision": "policy.evaluated",
				"write-dispatch": "operation.dispatched", "write-execution": "operation.executed", "write-commit": "mutation.committed",
			} {
				checkBenchmarkRecord(t, before[id], kind)
			}
			if test.terminal != "" {
				checkBenchmarkRecord(t, before["terminal"], test.terminal)
			} else if before["terminal"] != nil {
				t.Fatal("unexpected terminal record")
			}
			if test.verified {
				checkBenchmarkRecord(t, before[replay.VerificationRecordID], "mutation.verified")
			} else if before[replay.VerificationRecordID] != nil {
				t.Fatal("unexpected existing verification")
			}
			startTx := benchmarkFixtureTxID(t, db)
			// Use a fixed verification timestamp only for the cross-build evidence digest.
			result, err := reconcileMutation(t.Context(), db, reconcileRun, reconcileRequest, func() time.Time {
				return time.Unix(1700000000, 0)
			})
			if err != nil || result.Status != test.status {
				t.Fatalf("reconciliation result=%+v err=%v", result, err)
			}
			after, ticket := reconciliationRecords(t, db)
			verified := benchmarkFixtureIdentity(t, after, ticket)
			writes := benchmarkFixtureTxID(t, db) - startTx
			var resetWrites int
			var resetDuration time.Duration
			if test.status == reconciliationVerified {
				checkBenchmarkRecord(t, after[replay.VerificationRecordID], "mutation.verified")
				if writes != 1 || len(after) != len(before)+1 {
					t.Fatalf("verification must append exactly one record in one transaction: records=%d writes=%d", len(after), writes)
				}
				start := time.Now()
				err := resetReconciliationBenchmark(db)
				resetDuration = time.Since(start)
				if err != nil {
					t.Fatal(err)
				}
				resetWrites = benchmarkFixtureTxID(t, db) - startTx - writes
				if resetWrites != 1 {
					t.Fatalf("reset committed %d transactions, want 1", resetWrites)
				}
			} else if writes != 0 || verified != initial {
				t.Fatal("already verified and UNKNOWN fixtures must not be modified")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			persisted, persistedTicket := reconciliationRecords(t, reopened)
			if benchmarkFixtureIdentity(t, persisted, persistedTicket) != initial {
				t.Fatal("reopened evidence differs from the original fixture after reset or no-write operation")
			}
			// The comparison runner uses the exact keyed evidence digests and transaction counters.
			t.Logf("INVENTORY_FIXTURE %s %d %s %s %s %d %d %d", test.name, len(before), result.Status,
				initial, verified, writes, resetWrites, resetDuration.Nanoseconds())
		})
	}
}

func checkBenchmarkRecord(t *testing.T, raw []byte, kind string) {
	t.Helper()
	var record Record
	if err := json.Unmarshal(raw, &record); err != nil || record.Kind != kind {
		t.Fatalf("wanted %s: record=%+v error=%v", kind, record, err)
	}
}

func benchmarkFixtureIdentity(t *testing.T, records map[string][]byte, ticket []byte) string {
	t.Helper()
	encoded, err := json.Marshal(struct {
		Records map[string][]byte
		Ticket  []byte
	}{records, ticket})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func benchmarkFixtureTxID(t *testing.T, db *bolt.DB) int {
	t.Helper()
	var id int
	if err := db.View(func(tx *bolt.Tx) error {
		id = tx.ID()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return id
}
