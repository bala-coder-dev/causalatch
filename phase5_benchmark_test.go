package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func BenchmarkIncidentRuntimeAndStore(b *testing.B) {
	b.Run("durable_synthetic_run", func(b *testing.B) {
		db, err := openStore(filepath.Join(b.TempDir(), "runtime.db"))
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		if err := measureDurableSyntheticRuns(b, db, b.N, db.Close); err != nil {
			b.Fatal(err)
		}
	})
	b.Run("bbolt_read_open_and_copy", func(b *testing.B) {
		path := filepath.Join(b.TempDir(), "runtime.db")
		db, err := openStore(path)
		if err != nil {
			b.Fatal(err)
		}
		run := "00000000000000000000000000000001"
		err = runIncident(b.Context(), db, run, time.Minute, instantClock())
		closeErr := db.Close()
		if err != nil || closeErr != nil {
			b.Fatal(err, closeErr)
		}
		reader := incidentReader{path}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := reader.Incident(b.Context(), run); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func measureDurableSyntheticRuns(b *testing.B, db *bolt.DB, count int, closeDB func() error) error {
	closed := false
	b.Cleanup(func() {
		if !closed {
			if err := closeDB(); err != nil {
				b.Errorf("close durable benchmark database during cleanup: %v", err)
			}
		}
	})
	b.ResetTimer()
	var runErr error
	for i := range count {
		if runErr = runIncident(b.Context(), db, fmt.Sprintf("%032x", i+1), time.Minute, instantClock()); runErr != nil {
			break
		}
	}
	b.StopTimer()
	closed = true
	if err := closeDB(); err != nil {
		return errors.Join(runErr, fmt.Errorf("close durable benchmark database: %w", err))
	}
	return runErr
}

func TestDurableSyntheticBenchmarkTimerAndEvidence(t *testing.T) {
	const count = 2
	const commitsPerRun = 11
	var beforeClose, afterClose time.Duration
	var runs, closes int
	result := testing.Benchmark(func(b *testing.B) {
		runs++
		path := filepath.Join(b.TempDir(), "runtime.db")
		db, err := openStore(path)
		if err != nil {
			t.Error(err)
			return
		}
		var initialTx int
		if err := db.View(func(tx *bolt.Tx) error {
			initialTx = tx.ID()
			return nil
		}); err != nil {
			_ = db.Close()
			t.Error(err)
			return
		}
		if err := measureDurableSyntheticRuns(b, db, count, func() error {
			closes++
			beforeClose = b.Elapsed()
			time.Sleep(20 * time.Millisecond)
			err := db.Close()
			afterClose = b.Elapsed()
			return err
		}); err != nil {
			t.Error(err)
			return
		}
		reopened, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
		if err != nil {
			t.Error(err)
			return
		}
		defer reopened.Close()
		if err := reopened.View(func(tx *bolt.Tx) error {
			if got := tx.ID() - initialTx; got != count*commitsPerRun {
				return fmt.Errorf("persisted transactions = %d, want %d", got, count*commitsPerRun)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}
		for i := range count {
			run := fmt.Sprintf("%032x", i+1)
			evidence, err := snapshot(reopened, run)
			if err != nil {
				t.Error(err)
				return
			}
			var committed, verified, completed int
			for _, record := range evidence.Records {
				switch record.Kind {
				case "mutation.committed":
					committed++
				case "mutation.verified":
					verified++
				case "incident.completed":
					completed++
				}
			}
			version, err := ticketVersion(reopened, run)
			if err != nil || version != 2 || committed != 1 || verified != 1 || completed != 1 || len(evidence.Warnings) != 0 {
				t.Errorf("run %s: version=%d committed=%d verified=%d completed=%d warnings=%v err=%v",
					run, version, committed, verified, completed, evidence.Warnings, err)
			}
		}
	})
	if runs == 0 || closes != runs || beforeClose <= 0 || afterClose != beforeClose || result.T != beforeClose {
		t.Fatalf("runs=%d closes=%d elapsed before/after close=%s/%s result=%s", runs, closes, beforeClose, afterClose, result.T)
	}
}

func TestDurableSyntheticBenchmarkClosesOnRunError(t *testing.T) {
	closeErr := errors.New("injected close error")
	var got error
	var runs, closes int
	result := testing.Benchmark(func(b *testing.B) {
		runs++
		db, err := openStore(filepath.Join(b.TempDir(), "runtime.db"))
		if err != nil {
			t.Error(err)
			return
		}
		if err := runIncident(b.Context(), db, fmt.Sprintf("%032x", 1), time.Minute, instantClock()); err != nil {
			_ = db.Close()
			t.Error(err)
			return
		}
		got = measureDurableSyntheticRuns(b, db, 1, func() error {
			closes++
			return errors.Join(db.Close(), closeErr)
		})
	})
	if runs == 0 || result.N == 0 || closes != runs || !errors.Is(got, closeErr) || !strings.Contains(got.Error(), "run already exists") {
		t.Fatalf("iterations=%d runs=%d closes=%d err=%v", result.N, runs, closes, got)
	}
}
