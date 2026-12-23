package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

// Short read-only opens let the existing CLI retain exclusive write ownership
// during simulation. A request may receive a storage timeout while a run writes.
type incidentReader struct{ path string }

const runtimeEvidenceBytes = 8 << 20

func (r incidentReader) view(ctx context.Context, read func(*bolt.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Stat(r.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return replay.ErrNotFound
		}
		return err
	}
	timeout := 300 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
		if timeout <= 0 {
			return context.DeadlineExceeded
		}
	}
	db, err := bolt.Open(r.path, 0600, &bolt.Options{ReadOnly: true, Timeout: timeout})
	if ctx.Err() != nil {
		if db != nil {
			_ = db.Close()
		}
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.View(read); err != nil {
		return err
	}
	return ctx.Err()
}

func (r incidentReader) Incident(ctx context.Context, run string) (replay.RuntimeEvidence, error) {
	var result replay.RuntimeEvidence
	err := r.view(ctx, func(tx *bolt.Tx) error {
		var err error
		result, err = readRuntimeEvidence(ctx, tx, run, nil)
		return err
	})
	if err != nil {
		return replay.RuntimeEvidence{}, err
	}
	return result, nil
}

func readRuntimeEvidence(ctx context.Context, tx *bolt.Tx, run string, remainingBytes *int) (result replay.RuntimeEvidence, err error) {
	records := tx.Bucket(recordsBucket)
	if records == nil {
		return result, replay.ErrNotFound
	}
	bucket := records.Bucket([]byte(run))
	if bucket == nil {
		return result, replay.ErrNotFound
	}
	if tickets := tx.Bucket(ticketsBucket); tickets != nil {
		if value := tickets.Get([]byte(run)); len(value) == 1 {
			version := int(value[0])
			result.TicketVersion = &version
		}
	}
	if conflicts := tx.Bucket(conflictsBucket); conflicts != nil {
		result.Conflict = conflicts.Get([]byte(run)) != nil
	}
	remaining := runtimeEvidenceBytes
	err = bucket.ForEach(func(key, data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining -= len(data)
		if len(result.Records) >= replay.MaxEvidence || remaining < 0 {
			return replay.ErrLimit
		}
		var row Record
		if err := json.Unmarshal(data, &row); err != nil {
			return err
		}
		if row.Run != run || row.ID == "" || row.ID != string(key) {
			return errors.New("runtime record identity does not match its storage key")
		}
		const maxLabelBytes = 256
		if len(row.ID) > maxLabelBytes || len(row.Kind) > maxLabelBytes {
			return replay.ErrLimit
		}
		result.Records = append(result.Records, replay.Record{
			ID: row.ID, Kind: row.Kind, Parent: row.Parent, Operation: row.Operation, Resource: row.Resource,
			AtMS: row.At, Sequence: row.Sequence, Failed: row.Failed, Decision: row.Decision, Version: row.Version,
			DeadlineMS: row.Deadline, ElapsedMS: row.Elapsed, WaitFor: row.WaitFor,
		})
		return nil
	})
	if remainingBytes != nil {
		*remainingBytes = remaining
	}
	return result, err
}

func (r incidentReader) RunIDs(ctx context.Context, after string, limit int) ([]string, error) {
	page, err := r.runPage(ctx, after, limit, false)
	return page.IDs, err
}

func (r incidentReader) RunPage(ctx context.Context, after string, limit int) (replay.RunPage, error) {
	return r.runPage(ctx, after, limit, true)
}

func (r incidentReader) runPage(ctx context.Context, after string, limit int, withTotal bool) (replay.RunPage, error) {
	if limit < 1 || limit > 100 {
		return replay.RunPage{}, replay.ErrLimit
	}
	page := replay.RunPage{IDs: make([]string, 0, limit)}
	err := r.view(ctx, func(tx *bolt.Tx) error {
		bucket := tx.Bucket(recordsBucket)
		if bucket == nil {
			return nil
		}
		cursor := bucket.Cursor()
		key, _ := cursor.Seek([]byte(after))
		if string(key) == after && key != nil {
			key, _ = cursor.Next()
		}
		for ; key != nil && len(page.IDs) < limit; key, _ = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if id := string(key); replay.ValidID(id, 16) {
				page.IDs = append(page.IDs, id)
			}
		}
		if !withTotal {
			return nil
		}
		for key, _ := cursor.First(); key != nil; key, _ = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !replay.ValidID(string(key), 16) {
				continue
			}
			if page.Total == replay.MaxEvidence {
				page.TotalAtLeast = true
				break
			}
			page.Total++
		}
		return nil
	})
	if errors.Is(err, replay.ErrNotFound) {
		err = nil
	}
	return page, err
}
