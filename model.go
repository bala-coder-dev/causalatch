package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"causalatch/internal/storefence"
	bolt "go.etcd.io/bbolt"
)

type Ref struct {
	Trace string `json:"trace"`
	Span  string `json:"span"`
}

type Record struct {
	ID        string   `json:"id"`
	Run       string   `json:"run"`
	Kind      string   `json:"kind"`
	Label     string   `json:"label"`
	Layer     string   `json:"layer,omitempty"`
	At        int64    `json:"at"`
	End       int64    `json:"end,omitempty"`
	Source    string   `json:"source,omitempty"`
	Sequence  int      `json:"sequence,omitempty"`
	Operation string   `json:"operation,omitempty"`
	Parent    string   `json:"parent,omitempty"`
	Links     []Ref    `json:"links,omitempty"`
	WaitFor   []string `json:"waitFor,omitempty"`
	Resource  string   `json:"resource,omitempty"`
	Version   int      `json:"version,omitempty"`
	Decision  string   `json:"decision,omitempty"`
	Elapsed   int64    `json:"elapsed,omitempty"`
	Deadline  int64    `json:"deadline,omitempty"`
	Model     string   `json:"model,omitempty"`
	Input     *int64   `json:"input,omitempty"`
	Output    *int64   `json:"output,omitempty"`
	Failed    bool     `json:"failed,omitempty"`
}

type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

type Snapshot struct {
	ID           string   `json:"id"`
	Revision     int      `json:"revision"`
	Records      []Record `json:"records"`
	Edges        []Edge   `json:"edges"`
	Warnings     []string `json:"warnings"`
	Input        int64    `json:"input"`
	Output       int64    `json:"output"`
	MissingUsage int      `json:"missingUsage"`
}

var recordsBucket = []byte("records")
var runsBucket = []byte("runs")
var ticketsBucket = []byte("tickets")
var conflictsBucket = []byte("conflicts")
var errRecordConflict = errors.New("conflicting runtime record")

func openStore(path string) (*bolt.DB, error) {
	return openStoreContext(context.Background(), path, bolt.Options{})
}

func openStoreContext(ctx context.Context, path string, options bolt.Options) (*bolt.DB, error) {
	if err := storefence.CheckWriter(path); err != nil {
		return nil, err
	}
	db, err := openRuntimeBolt(ctx, path, runtimeWriteBudget, options)
	if err != nil {
		return nil, err
	}
	if err := storefence.CheckWriter(path); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{recordsBucket, runsBucket, ticketsBucket, conflictsBucket} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func putRecord(tx *bolt.Tx, row Record) error {
	bucket, err := tx.Bucket(recordsBucket).CreateBucketIfNotExists([]byte(row.Run))
	if err != nil {
		return err
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	key := []byte(row.ID)
	if previous := bucket.Get(key); previous != nil {
		if bytes.Equal(previous, raw) {
			return nil
		}
		// Abort any state update in the same transaction as the conflicting record.
		return errRecordConflict
	}
	return bucket.Put(key, raw)
}

func snapshot(db *bolt.DB, run string) (Snapshot, error) {
	result, _, err := readSnapshot(context.Background(), db, run, false)
	return result, err
}

func readSnapshot(ctx context.Context, db *bolt.DB, id string, requireTicket bool) (Snapshot, int, error) {
	result := Snapshot{ID: id, Records: []Record{}, Edges: []Edge{}, Warnings: []string{}}
	var version int
	err := db.View(func(tx *bolt.Tx) error {
		format, err := inspectRuntimeFormat(tx, liveRuntimeFormat)
		if err != nil {
			return err
		}
		run, err := format.run(id)
		if err != nil {
			return err
		}
		if run.ticket != nil {
			version = *run.ticket
		} else if requireTicket {
			return errors.New("ticket not found")
		}
		if run.conflict != nil {
			result.Warnings = append(result.Warnings, string(run.conflict))
		}
		_, err = run.scan(ctx, id, false, func(row Record) { result.Records = append(result.Records, row) })
		return err
	})
	if err != nil {
		return Snapshot{}, 0, err
	}
	return projectSnapshot(result), version, nil
}

func projectSnapshot(result Snapshot) Snapshot {
	sort.Slice(result.Records, func(i, j int) bool {
		a, b := result.Records[i], result.Records[j]
		if a.At != b.At {
			return a.At < b.At
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Sequence != b.Sequence {
			return a.Sequence < b.Sequence
		}
		return a.ID < b.ID
	})
	result.Revision = len(result.Records) + len(result.Warnings)
	byID := make(map[string]Record, len(result.Records))
	for _, row := range result.Records {
		byID[row.ID] = row
	}
	missing := false
	for _, row := range result.Records {
		if row.Parent != "" {
			if _, ok := byID[row.Parent]; ok {
				result.Edges = append(result.Edges, Edge{row.Parent, row.ID, "parent"})
			} else {
				missing = true
			}
		}
		for _, wait := range row.WaitFor {
			if _, ok := byID[wait]; ok {
				result.Edges = append(result.Edges, Edge{row.ID, wait, "wait"})
			} else {
				missing = true
			}
		}
		for _, link := range row.Links {
			target := "span:" + link.Trace + ":" + link.Span
			if _, ok := byID[target]; ok {
				result.Edges = append(result.Edges, Edge{row.ID, target, "link"})
			} else {
				missing = true
			}
		}
		if row.Layer == "model" && strings.HasPrefix(row.ID, "span:") {
			if row.Input == nil || row.Output == nil {
				result.MissingUsage++
			}
			if row.Input != nil {
				result.Input += *row.Input
			}
			if row.Output != nil {
				result.Output += *row.Output
			}
		}
	}
	if missing {
		result.Warnings = append(result.Warnings, "Some referenced operations are outside this snapshot.")
	}
	return result
}
