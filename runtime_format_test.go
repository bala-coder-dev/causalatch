package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

func TestConflictWarningByteLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   []byte
		failure string
	}{
		{"historical warning", []byte(historicalConflictWarning), ""},
		{"maximum UTF-8 bytes", []byte(strings.Repeat("é", maxConflictWarningBytes/2)), ""},
		{"one byte over", bytes.Repeat([]byte{'a'}, maxConflictWarningBytes+1), "exceeds"},
		{"oversized invalid UTF-8", bytes.Repeat([]byte{0xff}, maxConflictWarningBytes+1), "exceeds"},
		{"invalid UTF-8", []byte{0xff}, "encoding"},
		{"embedded NUL", []byte{'a', 0, 'b'}, "encoding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConflictMarker(tc.value)
			if tc.failure == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, replay.ErrUnavailable) || !strings.Contains(err.Error(), tc.failure) {
				t.Fatalf("expected %s validation failure, got %v", tc.failure, err)
			}
		})
	}
}

func TestRuntimeFormatCompatibility(t *testing.T) {
	tests := []struct {
		name                   string
		change                 func(*bolt.Tx) error
		liveError, strictError error
	}{
		{name: "legacy without runs", change: func(tx *bolt.Tx) error { return tx.DeleteBucket(runsBucket) }, strictError: replay.ErrUnavailable},
		{name: "without records", change: func(tx *bolt.Tx) error { return tx.DeleteBucket(recordsBucket) }, liveError: replay.ErrUnavailable, strictError: replay.ErrUnavailable},
		{name: "without tickets", change: func(tx *bolt.Tx) error { return tx.DeleteBucket(ticketsBucket) }, liveError: replay.ErrUnavailable, strictError: replay.ErrUnavailable},
		{name: "without conflicts", change: func(tx *bolt.Tx) error { return tx.DeleteBucket(conflictsBucket) }, liveError: replay.ErrUnavailable, strictError: replay.ErrUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runtime.db")
			db, err := openStore(path)
			if err != nil {
				t.Fatal(err)
			}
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
			db, err = bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.View(func(tx *bolt.Tx) error {
				for _, scenario := range []struct {
					policy runtimeFormatPolicy
					want   error
				}{{liveRuntimeFormat, tc.liveError}, {strictRuntimeFormat, tc.strictError}} {
					format, err := inspectRuntimeFormat(tx, scenario.policy)
					if !errors.Is(err, scenario.want) {
						t.Fatalf("policy %d: %v, want %v", scenario.policy, err, scenario.want)
					}
					if err == nil {
						if _, err := format.run("absent"); !errors.Is(err, replay.ErrNotFound) {
							t.Fatal(err)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("validation changed fixture bytes", err)
			}
		})
	}
}

func TestRuntimeFormatDistinguishesMissingAndMalformedEvidence(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, run := range []string{"no-ticket", "bad-ticket", "bad-record", "nested-ticket", "nested-conflict"} {
			if err := putRecord(tx, Record{Run: run, ID: "first", Kind: "operation.started"}); err != nil {
				return err
			}
		}
		if err := tx.Bucket(ticketsBucket).Put([]byte("bad-ticket"), []byte{0}); err != nil {
			return err
		}
		if err := tx.Bucket(ticketsBucket).Put([]byte("orphan"), []byte{1}); err != nil {
			return err
		}
		if _, err := tx.Bucket(ticketsBucket).CreateBucket([]byte("nested-ticket")); err != nil {
			return err
		}
		if _, err := tx.Bucket(conflictsBucket).CreateBucket([]byte("nested-conflict")); err != nil {
			return err
		}
		if err := tx.Bucket(recordsBucket).Put([]byte("scalar"), []byte("not a run")); err != nil {
			return err
		}
		return tx.Bucket(recordsBucket).Bucket([]byte("bad-record")).Put([]byte("last"), []byte("{"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(tx *bolt.Tx) error {
		format, err := inspectRuntimeFormat(tx, strictRuntimeFormat)
		if err != nil {
			return err
		}
		run, err := format.run("no-ticket")
		if err != nil || run.ticket != nil {
			t.Fatal("missing ticket is legitimate evidence", err)
		}
		for _, id := range []string{"bad-ticket", "orphan", "scalar", "nested-ticket", "nested-conflict"} {
			if _, err := format.run(id); !errors.Is(err, replay.ErrUnavailable) {
				t.Fatalf("%s: %v", id, err)
			}
		}
		run, err = format.run("bad-record")
		if err != nil {
			return err
		}
		if _, err := run.scan(context.Background(), "bad-record", true, nil); !errors.Is(err, replay.ErrUnavailable) {
			t.Fatal(err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
