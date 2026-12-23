package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

func TestReconciliationCommandRefusesInvalidDatabaseWithoutWriting(t *testing.T) {
	for _, kind := range []string{"missing", "empty", "not-bbolt", "missing-bucket", "corrupt-record", "wrong-record-key"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runtime.db")
			switch kind {
			case "empty":
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "not-bbolt":
				if err := os.WriteFile(path, []byte("unrelated file"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing-bucket":
				db, err := bolt.Open(path, 0600, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			case "corrupt-record", "wrong-record-key":
				db, fixture := reconciliationFixture(t, false, "")
				path = fixture
				raw := []byte("{")
				if kind == "wrong-record-key" {
					raw, _ = json.Marshal(Record{ID: "foreign", Run: reconcileRun, Kind: "mutation.verified"})
				}
				alterReconciliationFixture(t, db, func(_ *bolt.Tx, b *bolt.Bucket) error {
					return b.Put([]byte(replay.VerificationRecordID), raw)
				})
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			before, readErr := os.ReadFile(path)
			if kind != "missing" && readErr != nil {
				t.Fatal(readErr)
			}
			var out bytes.Buffer
			err := runReconciliationCommand(t.Context(), []string{"-db", path, "-run", reconcileRun, "-request", reconcileRequest}, &out, io.Discard)
			var result reconciliationResult
			if err == nil || json.Unmarshal(out.Bytes(), &result) != nil || result.Status != reconciliationUnknown {
				t.Fatalf("expected an explicit UNKNOWN and an error: %s %v", &out, err)
			}
			after, readErr := os.ReadFile(path)
			if kind == "missing" {
				if !errors.Is(readErr, os.ErrNotExist) {
					t.Fatal("missing database was created", readErr)
				}
			} else if readErr != nil || !bytes.Equal(before, after) {
				t.Fatal("invalid database was modified", readErr)
			}
		})
	}
}

func TestReconciliationCommandUsesExistingDatabase(t *testing.T) {
	db, path := reconciliationFixture(t, false, "incident.cancelled")
	before, ticket := reconciliationRecords(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{reconciliationVerified, reconciliationAlreadyVerified} {
		var out bytes.Buffer
		if err := runReconciliationCommand(t.Context(), []string{"-db", path, "-run", reconcileRun, "-request", reconcileRequest}, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		var result reconciliationResult
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Status != want {
			t.Fatalf("%+v %v", result, err)
		}
	}
	db, err := openReconciliationDB(t.Context(), path, mustFileInfo(t, path), true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after, next := reconciliationRecords(t, db)
	if len(after) != len(before)+1 || !bytes.Equal(ticket, next) {
		t.Fatal("repair changed ticket state or wrote more than one record")
	}
	for key, raw := range before {
		if !bytes.Equal(raw, after[key]) {
			t.Fatal("repair modified original evidence", key)
		}
	}
}

func mustFileInfo(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

type runtimeCrashLogger struct {
	bolt.DefaultLogger
	remaining int
	reached   func()
}

func (l *runtimeCrashLogger) Debugf(format string, _ ...any) {
	if format == "Committing transaction %d successfully" {
		l.remaining--
		if l.remaining == 0 {
			l.reached()
		}
	}
}

func TestReconciliationCrashChild(t *testing.T) {
	stage := os.Getenv("CAUSALATCH_RECONCILIATION_CRASH_STAGE")
	if stage == "" {
		t.Skip("subprocess fixture")
	}
	path := os.Getenv("CAUSALATCH_RECONCILIATION_CRASH_DB")
	reached := func() {
		if err := os.WriteFile(path+".ready", nil, 0600); err != nil {
			t.Error(err)
			return
		}
		time.Sleep(time.Minute)
	}
	switch stage {
	case "execution", "commit":
		// The success-path incident first durably records execution in
		// its eighth transaction and the ticket/commit pair in its ninth.
		at := 8
		if stage == "commit" {
			at++
		}
		logger := &runtimeCrashLogger{DefaultLogger: bolt.DefaultLogger{Logger: log.New(io.Discard, "", 0)}, remaining: at, reached: reached}
		db, err := bolt.Open(path, 0600, &bolt.Options{Logger: logger})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := runIncident(t.Context(), db, reconcileRun, time.Minute, instantClock()); err != nil {
			t.Fatal(err)
		}
	case "before-verification", "after-verification":
		db, err := openReconciliationDB(t.Context(), path, mustFileInfo(t, path), false)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		err = db.Update(func(tx *bolt.Tx) error {
			result := reconciliationResult{RunID: reconcileRun, RequestID: reconcileRequest, Status: reconciliationUnknown}
			added, err := reconcileInTransaction(t.Context(), tx, &result, time.Now)
			if err != nil {
				return err
			}
			if !added {
				return errors.New("fixture cannot reconcile")
			}
			if stage == "before-verification" {
				reached()
				return errors.New("fixture did not terminate before commit")
			}
			tx.OnCommit(reached)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("unknown crash stage", stage)
	}
	t.Fatal("fixture did not terminate at crash boundary")
}

func TestReconciliationProcessCrashRecovery(t *testing.T) {
	for _, stage := range []string{"execution", "commit", "before-verification", "after-verification"} {
		t.Run(stage, func(t *testing.T) {
			var path string
			if stage == "execution" || stage == "commit" {
				path = filepath.Join(t.TempDir(), "runtime.db")
				db, err := openStore(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				db, fixture := reconciliationFixture(t, false, "")
				path = fixture
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReconciliationCrashChild$")
			cmd.Env = append(os.Environ(), "CAUSALATCH_RECONCILIATION_CRASH_STAGE="+stage, "CAUSALATCH_RECONCILIATION_CRASH_DB="+path)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			})
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				if _, err := os.Stat(path + ".ready"); err == nil {
					break
				}
				select {
				case <-ctx.Done():
					_ = cmd.Wait()
					t.Fatalf("child did not reach %s: %s", stage, &output)
				case <-ticker.C:
				}
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil {
				t.Fatal("child exited cleanly")
			}
			evidence, err := (incidentReader{path}).Incident(t.Context(), reconcileRun)
			if err != nil {
				t.Fatal(err)
			}
			proof := replay.ProveMutation(evidence, reconcileRequest)
			if proof.Verified != (stage == "after-verification") {
				t.Fatalf("unexpected durability at %s: %+v", stage, proof)
			}
			wanted := reconciliationVerified
			version := 2
			switch stage {
			case "execution":
				wanted = reconciliationUnknown
				version = 1
			case "after-verification":
				wanted = reconciliationAlreadyVerified
			}
			if evidence.TicketVersion == nil || *evidence.TicketVersion != version {
				t.Fatal("unexpected crash recovery ticket version")
			}
			got, err := reconcileExisting(t.Context(), path, reconcileRun, reconcileRequest)
			if err != nil || got.Status != wanted {
				t.Fatalf("after %s: %+v %v", stage, got, err)
			}
			reopened, err := openReconciliationDB(t.Context(), path, mustFileInfo(t, path), true)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if v, err := ticketVersion(reopened, reconcileRun); err != nil || v != version {
				t.Fatal(v, err)
			}
			rows, _ := reconciliationRecords(t, reopened)
			wantRows := len(evidence.Records)
			if wanted == reconciliationVerified {
				wantRows++
			}
			if len(rows) != wantRows || rows["write-dispatch"] == nil || rows["terminal"] != nil {
				t.Fatal("reconciliation unexpectedly changed runtime evidence")
			}
		})
	}
}
