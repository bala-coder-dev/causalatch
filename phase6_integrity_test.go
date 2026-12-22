package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

const crashRun = "1234567890abcdef1234567890abcdef"

func TestPhase6CrashWriter(t *testing.T) {
	dir := os.Getenv("CAUSALATCH_TEST_CRASH_DIR")
	if dir == "" {
		t.Skip("subprocess fixture")
	}
	db, err := openStore(filepath.Join(dir, "crash.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := runIncident(t.Context(), db, crashRun, time.Minute, instantClock()); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(ticketsBucket).Put([]byte(crashRun), []byte{3}); err != nil {
			return err
		}
		if err := putRecord(tx, Record{Run: crashRun, ID: "uncommitted", Kind: "mutation.committed", Version: 3}); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0600); err != nil {
			return err
		}
		// The parent kills this process while the transaction is active.
		time.Sleep(time.Minute)
		return errors.New("crash fixture timed out")
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPhase6ProcessCrashPreservesCommittedEvidence(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPhase6CrashWriter$")
	cmd.Env = append(os.Environ(), "CAUSALATCH_TEST_CRASH_DIR="+dir)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	defer func() { _ = cmd.Process.Kill() }()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			_ = cmd.Wait()
			t.Fatalf("child did not reach the transaction: %s", output.String())
		case <-ticker.C:
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("expected an interrupted subprocess")
	}
	reader := incidentReader{filepath.Join(dir, "crash.db")}
	runtime, err := reader.Incident(t.Context(), crashRun)
	if err != nil || runtime.TicketVersion == nil || *runtime.TicketVersion != 2 || slices.ContainsFunc(runtime.Records, func(row replay.Record) bool { return row.ID == "uncommitted" }) {
		t.Fatalf("interrupted transaction leaked after restart: %+v, %v", runtime, err)
	}
	view, err := (replay.Engine{Runtime: reader}).Replay(t.Context(), crashRun)
	if err != nil || len(view.Explanation.Mutations) != 1 || !view.Explanation.Mutations[0].Verified {
		t.Fatalf("previous commit no longer verified: %+v, %v", view.Explanation, err)
	}
}

func TestPhase6PageAndCorruptRuntimeSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "read.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	otherRun := "2234567890abcdef1234567890abcdef"
	err = db.Update(func(tx *bolt.Tx) error {
		for _, id := range []string{crashRun, otherRun, "ignored"} {
			if err := putRecord(tx, Record{Run: id, ID: "first", Kind: "operation.started"}); err != nil {
				return err
			}
		}
		bucket := tx.Bucket(recordsBucket).Bucket([]byte(crashRun))
		return bucket.Put([]byte("last"), []byte(`{"id":"other","run":"`+crashRun+`"}`))
	})
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	reader := incidentReader{path}
	page, err := reader.RunPage(t.Context(), crashRun, 1)
	if err != nil || !slices.Equal(page.IDs, []string{otherRun}) || page.Total != 2 || page.TotalAtLeast {
		t.Fatal(page, err)
	}
	if result, err := reader.Incident(t.Context(), crashRun); err == nil || len(result.Records) != 0 {
		t.Fatalf("partial runtime rows escaped a corrupt snapshot: %+v, %v", result, err)
	}
}
