package main

import (
	"testing"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

type reconciliationBenchmarkCase struct {
	name     string
	status   string
	verified bool
	terminal string
	fill     int
}

var reconciliationBenchmarkCases = []reconciliationBenchmarkCase{
	{name: "first-verification", status: reconciliationVerified},
	{name: "already-verified", status: reconciliationAlreadyVerified, verified: true, terminal: "incident.completed"},
	{name: "unknown", status: reconciliationUnknown, terminal: "incident.denied"},
	{name: "near-record-limit", status: reconciliationVerified, fill: replay.MaxEvidence - 1},
}

func (tc reconciliationBenchmarkCase) fixture(t testing.TB) (*bolt.DB, string) {
	t.Helper()
	db, path := reconciliationFixture(t, tc.verified, tc.terminal)
	if tc.fill > 0 {
		if err := db.Update(func(tx *bolt.Tx) error {
			return fillReconciliationRun(tx, tx.Bucket(recordsBucket).Bucket([]byte(reconcileRun)), tc.fill)
		}); err != nil {
			t.Fatal(err)
		}
	}
	return db, path
}

func resetReconciliationBenchmark(db *bolt.DB) error {
	return db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(recordsBucket).Bucket([]byte(reconcileRun)).Delete([]byte(replay.VerificationRecordID))
	})
}

func BenchmarkReconciliation(b *testing.B) {
	for _, tc := range reconciliationBenchmarkCases {
		b.Run(tc.name, func(b *testing.B) {
			db, _ := tc.fixture(b)
			b.ReportAllocs()
			for b.Loop() {
				result, err := reconcileMutation(b.Context(), db, reconcileRun, reconcileRequest, time.Now)
				if err != nil || result.Status != tc.status {
					b.Fatalf("result=%+v err=%v", result, err)
				}
				if tc.status == reconciliationVerified {
					b.StopTimer()
					if err := resetReconciliationBenchmark(db); err != nil {
						b.Fatal(err)
					}
					b.StartTimer()
				}
			}
		})
	}
}
