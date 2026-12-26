package main

import (
	"context"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

// Each investigation reads a fresh read-only bbolt snapshot.
type incidentReader struct{ path string }

func (r incidentReader) view(ctx context.Context, read func(runtimeFormat) error) error {
	db, err := openRuntimeBolt(ctx, r.path, runtimeReadBudget, bolt.Options{ReadOnly: true})
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.View(func(tx *bolt.Tx) error {
		format, err := inspectRuntimeFormat(tx, liveRuntimeFormat)
		if err != nil {
			return err
		}
		return read(format)
	}); err != nil {
		return err
	}
	return ctx.Err()
}

func (r incidentReader) Incident(ctx context.Context, run string) (replay.RuntimeEvidence, error) {
	var result replay.RuntimeEvidence
	err := r.view(ctx, func(format runtimeFormat) error {
		var err error
		result, err = format.evidence(ctx, run, nil)
		return err
	})
	if err != nil {
		return replay.RuntimeEvidence{}, err
	}
	return result, nil
}

func readRuntimeEvidence(ctx context.Context, tx *bolt.Tx, run string, remainingBytes *int) (replay.RuntimeEvidence, error) {
	format, err := inspectRuntimeFormat(tx, liveRuntimeFormat)
	if err != nil {
		return replay.RuntimeEvidence{}, err
	}
	return format.evidence(ctx, run, remainingBytes)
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
	err := r.view(ctx, func(format runtimeFormat) error {
		cursor := format.records.Cursor()
		key, value := cursor.Seek([]byte(after))
		if string(key) == after && key != nil {
			key, value = cursor.Next()
		}
		for ; key != nil && len(page.IDs) < limit; key, value = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if id := string(key); replay.ValidID(id, 16) {
				if value != nil {
					return malformedRuntime("scalar run entry")
				}
				page.IDs = append(page.IDs, id)
			}
		}
		if !withTotal {
			return nil
		}
		for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !replay.ValidID(string(key), 16) {
				continue
			}
			if value != nil {
				return malformedRuntime("scalar run entry")
			}
			if page.Total == replay.MaxEvidence {
				page.TotalAtLeast = true
				break
			}
			page.Total++
		}
		return nil
	})
	if err != nil {
		return replay.RunPage{}, err
	}
	return page, nil
}
