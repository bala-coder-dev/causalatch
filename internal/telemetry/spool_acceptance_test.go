package telemetry

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func spoolTestRow(id int) Span {
	return Span{TraceID: fmt.Sprintf("%032x", id), SpanID: "0000000000000001", Service: "fixture", Name: "chat", Start: 1, End: 2}
}

func TestDurableSpoolCapacityIsolation(t *testing.T) {
	first, second := spoolTestRow(1), spoolTestRow(2)
	encoded, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []string{"identities", "pending spans", "serialized bytes", "bbolt high-water bytes"} {
		t.Run(limit, func(t *testing.T) {
			limits := durableLimits
			switch limit {
			case "identities":
				limits.identities = 1
			case "pending spans":
				limits.pendingSpans = 1
			case "serialized bytes":
				limits.pendingBytes = uint64(len(encoded) + 1)
			}
			s, _ := testSpool(t, limits)
			if err := s.admit(t.Context(), []Span{first}); err != nil {
				t.Fatal(err)
			}
			if limit == "bbolt high-water bytes" {
				if err := s.db.View(func(tx *bolt.Tx) error { limits.fileBytes = uint64(tx.Size()); return nil }); err != nil {
					t.Fatal(err)
				}
				s.limits = limits
			}
			before := observedCounts(t, s)
			if before != (spoolCounts{1, 1, uint64(len(encoded) + 1)}) {
				t.Fatal(before)
			}
			if err := s.admit(t.Context(), []Span{first}); err != nil {
				t.Fatalf("same identity at capacity: %v", err)
			}
			if err := s.admit(t.Context(), []Span{first, second}); !errors.Is(err, errSpoolFull) {
				t.Fatalf("new identity should independently hit %s: %v", limit, err)
			}
			if after := observedCounts(t, s); before != after {
				t.Fatal("capacity failure changed authoritative accounting", after)
			}
			if err := s.db.View(func(tx *bolt.Tx) error {
				if tx.Bucket(spoolLedger).Get([]byte(second.TraceID+second.SpanID)) != nil {
					t.Fatal("capacity failure partially admitted a new identity")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDurableSpoolRejectsInconsistentStartup(t *testing.T) {
	row := spoolTestRow(1)
	ledgerKey := []byte(row.TraceID + row.SpanID)
	for _, tc := range []struct {
		name    string
		corrupt func(*bolt.Tx) error
	}{
		{"missing ledger", func(tx *bolt.Tx) error { return tx.DeleteBucket(spoolLedger) }},
		{"missing ledger entry", func(tx *bolt.Tx) error { return tx.Bucket(spoolLedger).Delete(ledgerKey) }},
		{"extra ledger entry", func(tx *bolt.Tx) error {
			second := spoolTestRow(2)
			return tx.Bucket(spoolLedger).Put([]byte(second.TraceID+second.SpanID), make([]byte, 32))
		}},
		{"malformed digest", func(tx *bolt.Tx) error { return tx.Bucket(spoolLedger).Put(ledgerKey, []byte("short")) }},
		{"digest differs from outstanding evidence", func(tx *bolt.Tx) error { return tx.Bucket(spoolLedger).Put(ledgerKey, make([]byte, 32)) }},
		{"missing accounting", func(tx *bolt.Tx) error { return tx.Bucket(spoolMeta).Delete(spoolCountsKey) }},
		{"missing quarantine bucket", func(tx *bolt.Tx) error { return tx.DeleteBucket(spoolQuarantine) }},
		{"pending bytes disagree", func(tx *bolt.Tx) error {
			meta := tx.Bucket(spoolMeta)
			counts, err := countsFrom(meta)
			if err != nil {
				return err
			}
			counts.pendingBytes++
			return counts.put(meta)
		}},
		{"batch span count disagrees", func(tx *bolt.Tx) error {
			pending := tx.Bucket(spoolPending)
			key, value := pending.Cursor().First()
			record := bytes.Clone(value)
			binary.BigEndian.PutUint64(record, 2)
			return pending.Put(key, record)
		}},
		{"duplicate pending and quarantine batch", func(tx *bolt.Tx) error {
			key, value := tx.Bucket(spoolPending).Cursor().First()
			return tx.Bucket(spoolQuarantine).Put(key, value)
		}},
		{"quarantine payload loses bytes", func(tx *bolt.Tx) error {
			pending := tx.Bucket(spoolPending)
			key, value := pending.Cursor().First()
			key = bytes.Clone(key)
			if err := tx.Bucket(spoolQuarantine).Put(key, bytes.Clone(value[:len(value)-1])); err != nil {
				return err
			}
			return pending.Delete(key)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path := testSpool(t, durableLimits)
			if err := s.admit(t.Context(), []Span{row}); err != nil {
				t.Fatal(err)
			}
			if err := s.db.Update(tc.corrupt); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenSpool(path)
			if err == nil {
				_ = reopened.Close()
				t.Fatal("startup accepted corrupt state")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("rejected startup altered spool", err)
			}
		})
	}
	t.Run("zero length existing file", func(t *testing.T) {
		_, original := testSpool(t, durableLimits)
		path := filepath.Join(filepath.Dir(original), "uncertain.db")
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if s, err := OpenSpool(path); err == nil {
			_ = s.Close()
			t.Fatal("existing empty file was initialized")
		}
		if info, err := os.Stat(path); err != nil || info.Size() != 0 {
			t.Fatal("uncertain file changed", err)
		}
	})
	t.Run("missing database on initialized volume", func(t *testing.T) {
		s, path := testSpool(t, durableLimits)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if replacement, err := OpenSpool(path); err == nil {
			_ = replacement.Close()
			t.Fatal("startup replaced a missing initialized spool")
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	})
}

func TestDurableSpoolRestartRetryAndReclamation(t *testing.T) {
	s, path := testSpool(t, durableLimits)
	delivered, quarantined := spoolTestRow(1), spoolTestRow(2)
	for _, row := range []Span{delivered, quarantined} {
		if err := s.admit(t.Context(), []Span{row}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.next()
	if err != nil || first.key == nil {
		t.Fatal(err)
	}
	if err := s.finish(t.Context(), first, false); err != nil {
		t.Fatal(err)
	}
	second, err := s.next()
	if err != nil || second.key == nil {
		t.Fatal(err)
	}
	if err := s.finish(t.Context(), second, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The original milestone created valid databases without a marker.
	if err := os.Remove(path + ".initialized"); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := os.Stat(path + ".initialized"); err != nil {
		t.Fatal(err)
	}
	want := spoolCounts{2, 1, uint64(len(second.payload()))}
	if got := observedCounts(t, s); want != got {
		t.Fatal(got)
	}
	if err := s.db.View(func(tx *bolt.Tx) error {
		if key, _ := tx.Bucket(spoolPending).Cursor().First(); key != nil ||
			tx.Bucket(spoolQuarantine).Get(first.key) != nil ||
			!bytes.Equal(tx.Bucket(spoolQuarantine).Get(second.key), second.record) {
			t.Fatal("delivered or quarantined payload states are inconsistent")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.admit(t.Context(), []Span{delivered, quarantined}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []Span{delivered, quarantined} {
		row.End++
		if err := s.admit(t.Context(), []Span{spoolTestRow(3), row}); !errors.Is(err, errSpoolConflict) {
			t.Fatal("conflict after restart was not rejected", err)
		}
	}
	if got := observedCounts(t, s); want != got {
		t.Fatal(got)
	}
}
