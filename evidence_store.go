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
	db, err := bolt.Open(r.path, 0600, &bolt.Options{ReadOnly: true, Timeout: 300 * time.Millisecond})
	if err != nil {
		return err
	}
	defer db.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.View(read)
}

func (r incidentReader) Incident(ctx context.Context, run string) (replay.RuntimeEvidence, error) {
	var result replay.RuntimeEvidence
	err := r.view(ctx, func(tx *bolt.Tx) error {
		records := tx.Bucket(recordsBucket)
		if records == nil {
			return replay.ErrNotFound
		}
		bucket := records.Bucket([]byte(run))
		if bucket == nil {
			return replay.ErrNotFound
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
		return bucket.ForEach(func(_, data []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(result.Records) >= replay.MaxEvidence {
				return replay.ErrLimit
			}
			var row Record
			if err := json.Unmarshal(data, &row); err != nil {
				return err
			}
			result.Records = append(result.Records, replay.Record{
				ID: row.ID, Kind: row.Kind, Parent: row.Parent, Operation: row.Operation, Resource: row.Resource,
				AtMS: row.At, Sequence: row.Sequence, Failed: row.Failed, Decision: row.Decision, Version: row.Version,
				DeadlineMS: row.Deadline, ElapsedMS: row.Elapsed, WaitFor: row.WaitFor,
			})
			return nil
		})
	})
	return result, err
}

func (r incidentReader) RunIDs(ctx context.Context, after string, limit int) ([]string, error) {
	if limit < 1 || limit > 100 {
		return nil, replay.ErrLimit
	}
	ids := make([]string, 0, limit)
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
		for ; key != nil && len(ids) < limit; key, _ = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if id := string(key); replay.ValidID(id, 16) {
				ids = append(ids, id)
			}
		}
		return nil
	})
	if errors.Is(err, replay.ErrNotFound) {
		err = nil
	}
	return ids, err
}

func (r incidentReader) CountRuns(ctx context.Context) (int, bool, error) {
	count := 0
	capped := false
	err := r.view(ctx, func(tx *bolt.Tx) error {
		bucket := tx.Bucket(recordsBucket)
		if bucket == nil {
			return nil
		}
		cursor := bucket.Cursor()
		for key, _ := cursor.First(); key != nil; key, _ = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !replay.ValidID(string(key), 16) {
				continue
			}
			if count == replay.MaxEvidence {
				capped = true
				break
			}
			count++
		}
		return nil
	})
	if errors.Is(err, replay.ErrNotFound) {
		err = nil
	}
	return count, capped, err
}
