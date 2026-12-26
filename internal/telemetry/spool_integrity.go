package telemetry

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"

	bolt "go.etcd.io/bbolt"
)

type CheckpointIdentity struct {
	Endpoint         string
	TableUUID        string
	Identities       uint64
	OutstandingSpans uint64
	OutstandingBytes uint64
	Mismatch         bool
}

// InspectCheckpoint verifies an existing spool snapshot without opening a writer.
func InspectCheckpoint(tx *bolt.Tx, path string) (CheckpointIdentity, error) {
	var identity CheckpointIdentity
	info, err := os.Lstat(path + ".initialized")
	if err != nil {
		return identity, err
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return identity, errors.New("invalid spool initialization marker")
	}
	s := Spool{limits: durableLimits}
	if err := s.validate(tx); err != nil {
		return identity, err
	}
	meta := tx.Bucket(spoolMeta)
	endpoint, uuid, ok := strings.Cut(string(meta.Get(spoolDestinationKey)), "\n")
	if !ok || endpoint == "" || !validTableUUID(uuid) {
		return identity, errors.New("checkpoint requires an original spool binding")
	}
	counts, err := countsFrom(meta)
	if err != nil {
		return identity, err
	}
	return CheckpointIdentity{
		Endpoint: endpoint, TableUUID: uuid, Identities: counts.identities,
		OutstandingSpans: counts.pendingSpans, OutstandingBytes: counts.pendingBytes,
		Mismatch: s.mismatch.Load(),
	}, nil
}

func ledgerKeyValid(key []byte) bool {
	var id [24]byte
	if len(key) != hex.EncodedLen(len(id)) {
		return false
	}
	for _, digit := range key {
		if digit >= 'A' && digit <= 'F' {
			return false
		}
	}
	if _, err := hex.Decode(id[:], key); err != nil {
		return false
	}
	return [16]byte(id[:16]) != [16]byte{} && [8]byte(id[16:]) != [8]byte{}
}

func (s *Spool) validate(tx *bolt.Tx) error {
	for _, name := range [][]byte{spoolMeta, spoolLedger, spoolPending, spoolQuarantine} {
		if tx.Bucket(name) == nil {
			return errors.New("unrecognized or incomplete telemetry spool")
		}
	}
	meta, ledger := tx.Bucket(spoolMeta), tx.Bucket(spoolLedger)
	expected, err := countsFrom(meta)
	if err != nil {
		return err
	}
	if expected.identities > s.limits.identities || expected.pendingSpans > s.limits.pendingSpans ||
		expected.pendingBytes > s.limits.pendingBytes || expected.pendingSpans > expected.identities {
		return errors.New("telemetry spool accounting exceeds limits")
	}
	if len(meta.Get(spoolDestinationKey)) == 0 && expected != (spoolCounts{}) {
		return errors.New("unbound telemetry spool contains evidence")
	}
	if flag := meta.Get(spoolMismatchKey); flag != nil {
		if !bytes.Equal(flag, []byte{1}) {
			return errors.New("invalid telemetry spool destination status")
		}
		s.mismatch.Store(true)
	}
	var actual spoolCounts
	if err := ledger.ForEach(func(key, digest []byte) error {
		actual.identities++
		if actual.identities > expected.identities || len(digest) != sha256.Size || !ledgerKeyValid(key) {
			return errors.New("invalid telemetry spool ledger entry")
		}
		return nil
	}); err != nil {
		return err
	}
	if actual.identities != expected.identities {
		return errors.New("telemetry spool ledger count disagrees with accounting")
	}
	pending, quarantine := tx.Bucket(spoolPending), tx.Bucket(spoolQuarantine)
	seen := make(map[string]struct{}, int(expected.pendingSpans))
	var observedQuarantine quarantineCounts
	for _, queue := range []*bolt.Bucket{pending, quarantine} {
		if err := queue.ForEach(func(key, record []byte) error {
			if !validBatchRecord(key, record) || binary.BigEndian.Uint64(key) > pending.Sequence() ||
				(queue == quarantine && (pending.Get(key) != nil || pending.Bucket(key) != nil)) {
				return errors.New("invalid telemetry spool queue entry")
			}
			batch := pendingBatch{key: key, record: record}
			if queue == quarantine {
				observedQuarantine.add(batch)
			}
			actual.pendingSpans += batch.spanCount()
			actual.pendingBytes += uint64(len(batch.payload()))
			if actual.pendingSpans > expected.pendingSpans || actual.pendingBytes > expected.pendingBytes {
				return errors.New("telemetry spool queue exceeds recorded accounting")
			}
			return validateQueuedPayload(batch, ledger, seen)
		}); err != nil {
			return err
		}
	}
	if actual != expected {
		return errors.New("telemetry spool queue disagrees with accounting")
	}
	if recorded, err := quarantineFrom(meta, observedQuarantine); err != nil || recorded != observedQuarantine {
		return errors.New("telemetry spool quarantine observation disagrees with queue")
	}
	s.legacyQuarantine = observedQuarantine
	if times := tx.Bucket(spoolPendingTimes); times != nil {
		if err := times.ForEach(func(key, value []byte) error {
			if len(key) != 8 || len(value) != 8 || int64(binary.BigEndian.Uint64(value)) <= 0 || pending.Get(key) == nil {
				return errors.New("invalid telemetry spool pending admission time")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func validBatchRecord(key, record []byte) bool {
	return len(key) == 8 && binary.BigEndian.Uint64(key) > 0 && len(record) > 8 &&
		len(record) <= durableBatchBytes+8 && binary.BigEndian.Uint64(record) > 0 &&
		binary.BigEndian.Uint64(record) <= durableBatchSpans
}

func validateQueuedPayload(batch pendingBatch, ledger *bolt.Bucket, seen map[string]struct{}) error {
	var count uint64
	for rest := batch.payload(); len(rest) != 0; {
		line, remaining, found := bytes.Cut(rest, []byte{'\n'})
		rest = remaining
		var row struct {
			TraceID string `json:"trace_id"`
			SpanID  string `json:"span_id"`
		}
		count++
		if !found || count > batch.spanCount() || json.Unmarshal(line, &row) != nil {
			return errors.New("invalid telemetry spool queued payload")
		}
		key := row.TraceID + row.SpanID
		digest := sha256.Sum256(line)
		if len(row.TraceID) != 32 || len(row.SpanID) != 16 || !bytes.Equal(ledger.Get([]byte(key)), digest[:]) {
			return errors.New("telemetry spool queued payload disagrees with ledger")
		}
		if _, exists := seen[key]; exists {
			return errors.New("duplicate identity in telemetry spool queues")
		}
		seen[key] = struct{}{}
	}
	if count != batch.spanCount() {
		return errors.New("telemetry spool batch span count disagrees with payload")
	}
	return nil
}
