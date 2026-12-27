package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

const runtimeEvidenceBytes = 8 << 20

// Conflict warnings are legacy human-readable metadata, with a separate cap
// from the runtime record budget.
const maxConflictWarningBytes = 4 << 10

type runtimeFormatPolicy uint8

const (
	liveRuntimeFormat runtimeFormatPolicy = iota
	strictRuntimeFormat
)

// runtimeFormat borrows bbolt buckets for the lifetime of the caller's
// transaction. Opening, fencing, committing and closing remain caller-owned.
type runtimeFormat struct {
	records, tickets, conflicts *bolt.Bucket
}

func inspectRuntimeFormat(tx *bolt.Tx, policy runtimeFormatPolicy) (runtimeFormat, error) {
	format := runtimeFormat{tx.Bucket(recordsBucket), tx.Bucket(ticketsBucket), tx.Bucket(conflictsBucket)}
	if format.records == nil || format.tickets == nil || format.conflicts == nil {
		return runtimeFormat{}, malformedRuntime("missing required bucket")
	}
	if policy == strictRuntimeFormat && tx.Bucket(runsBucket) == nil {
		return runtimeFormat{}, malformedRuntime("missing runs bucket")
	}
	return format, nil
}

func malformedRuntime(reason string) error {
	return fmt.Errorf("%w: invalid runtime storage: %s", replay.ErrUnavailable, reason)
}

type runtimeRun struct {
	records  *bolt.Bucket
	ticket   *int
	conflict []byte
}

func (f runtimeFormat) run(id string) (runtimeRun, error) {
	key := []byte(id)
	records := f.records.Bucket(key)
	ticket, err := runtimeMetadata(f.tickets, key)
	if err != nil {
		return runtimeRun{}, err
	}
	conflict, err := runtimeMetadata(f.conflicts, key)
	if err != nil {
		return runtimeRun{}, err
	}
	if conflict != nil {
		if err := validateConflictMarker(conflict); err != nil {
			return runtimeRun{}, err
		}
	}
	if records == nil {
		if f.records.Get(key) != nil || ticket != nil || conflict != nil {
			return runtimeRun{}, malformedRuntime("run metadata without a records bucket")
		}
		return runtimeRun{}, replay.ErrNotFound
	}
	var version *int
	if ticket != nil {
		v, err := decodeRuntimeTicket(ticket)
		if err != nil {
			return runtimeRun{}, err
		}
		version = &v
	}
	return runtimeRun{records, version, conflict}, nil
}

// Historical writers stored plain-text warnings. Keep their contents opaque.
func validateConflictMarker(value []byte) error {
	if len(value) > maxConflictWarningBytes {
		return malformedRuntime(fmt.Sprintf("conflict warning exceeds %d bytes", maxConflictWarningBytes))
	}
	if len(value) == 0 || !utf8.Valid(value) || bytes.IndexByte(value, 0) >= 0 {
		return malformedRuntime("invalid conflict warning encoding")
	}
	return nil
}

// A records-driven scan cannot discover orphan entries in this bucket.
func (f runtimeFormat) validateConflicts() error {
	return f.conflicts.ForEach(func(key, value []byte) error {
		if !replay.ValidID(string(key), 16) {
			return malformedRuntime("invalid conflict run key")
		}
		if err := validateConflictMarker(value); err != nil {
			return err
		}
		if f.records.Bucket(key) == nil {
			return malformedRuntime("checkpoint conflict without a records bucket")
		}
		return nil
	})
}

func runtimeMetadata(bucket *bolt.Bucket, key []byte) ([]byte, error) {
	found, value := bucket.Cursor().Seek(key)
	if !bytes.Equal(found, key) {
		return nil, nil
	}
	if value == nil {
		return nil, malformedRuntime("bucket where runtime metadata value is required")
	}
	return value, nil
}

func decodeRuntimeTicket(value []byte) (int, error) {
	if len(value) != 1 || value[0] == 0 {
		return 0, malformedRuntime("invalid ticket version encoding")
	}
	return int(value[0]), nil
}

// scan walks a single run in key order. A bounded consumer gets the original
// investigation and recovery limits. The legacy CLI keeps its read contract.
func (r runtimeRun) scan(ctx context.Context, run string, bounded bool, accept func(Record)) (int, error) {
	remaining, count := runtimeEvidenceBytes, 0
	err := r.records.ForEach(func(key, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if raw == nil {
			return malformedRuntime("nested bucket where runtime record is required")
		}
		remaining -= len(raw)
		if bounded && (count >= replay.MaxEvidence || remaining < 0) {
			return replay.ErrLimit
		}
		var row Record
		if json.Unmarshal(raw, &row) != nil {
			return malformedRuntime("invalid record encoding")
		}
		if row.Run != run || row.ID == "" || row.ID != string(key) {
			return malformedRuntime("record identity does not match storage key")
		}
		if bounded && (len(row.ID) > 256 || len(row.Kind) > 256) {
			return replay.ErrLimit
		}
		count++
		if accept != nil {
			accept(row)
		}
		return nil
	})
	if err == nil {
		err = ctx.Err()
	}
	return remaining, err
}

func (f runtimeFormat) evidence(ctx context.Context, id string, remainingBytes *int) (replay.RuntimeEvidence, error) {
	run, err := f.run(id)
	if err != nil {
		return replay.RuntimeEvidence{}, err
	}
	result := replay.RuntimeEvidence{TicketVersion: run.ticket, Conflict: run.conflict != nil}
	remaining, err := run.scan(ctx, id, true, func(row Record) {
		result.Records = append(result.Records, replay.Record{
			ID: row.ID, Kind: row.Kind, Parent: row.Parent, Operation: row.Operation, Resource: row.Resource,
			AtMS: row.At, Sequence: row.Sequence, Failed: row.Failed, Decision: row.Decision, Version: row.Version,
			DeadlineMS: row.Deadline, ElapsedMS: row.Elapsed, WaitFor: row.WaitFor,
		})
	})
	if err != nil {
		return replay.RuntimeEvidence{}, err
	}
	if remainingBytes != nil {
		*remainingBytes = remaining
	}
	return result, nil
}
