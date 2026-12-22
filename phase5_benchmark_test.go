package main

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkIncidentRuntimeAndStore(b *testing.B) {
	b.Run("durable_synthetic_run", func(b *testing.B) {
		db, err := openStore(filepath.Join(b.TempDir(), "runtime.db"))
		if err != nil {
			b.Fatal(err)
		}
		defer db.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			if err := runIncident(b.Context(), db, fmt.Sprintf("%032x", i+1), time.Minute, instantClock()); err != nil {
				b.Fatal(err)
			}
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
