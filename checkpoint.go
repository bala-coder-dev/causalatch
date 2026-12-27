package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/storefence"
	"causalatch/internal/telemetry"
	bolt "go.etcd.io/bbolt"
)

func checkpointFiles(args []string, hold io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("checkpoint-files", flag.ContinueOnError)
	runtime := flags.String("runtime", "", "runtime database file")
	spool := flags.String("spool", "", "spool database file")
	dir := flags.String("capture", "", "private staging directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *runtime == "" || *spool == "" || flags.NArg() != 0 {
		return errors.New("specify -runtime and -spool")
	}
	if *dir != "" {
		for _, path := range []string{*runtime, *spool} {
			if info, err := os.Lstat(path + storefence.Suffix); err != nil || !info.Mode().IsRegular() {
				return errors.New("checkpoint capture requires both persistent writer fences")
			}
		}
		// Drain admitted simulations (including their telemetry flush) before
		// opening either source file. The persistent fences block admission.
		lease, err := lockRuntime(context.Background(), *runtime, 10*time.Second)
		if err != nil {
			return err
		}
		defer lease.Close()
	}
	r, err := openCheckpointDB(*runtime)
	if err != nil {
		return err
	}
	defer r.Close()
	s, err := openCheckpointDB(*spool)
	if err != nil {
		return err
	}
	defer s.Close()

	var metadata struct {
		RuntimeTx int
		SpoolTx   int
		Spool     telemetry.CheckpointIdentity
	}
	if err := r.View(func(tx *bolt.Tx) error {
		metadata.RuntimeTx = tx.ID()
		if err := validateCheckpointRuntime(tx); err != nil {
			return err
		}
		return writeCheckpointBolt(tx, *dir, "runtime.db")
	}); err != nil {
		return err
	}
	if err := s.View(func(tx *bolt.Tx) error {
		metadata.SpoolTx = tx.ID()
		var err error
		metadata.Spool, err = telemetry.InspectCheckpoint(tx, *spool)
		if err != nil {
			return err
		}
		return writeCheckpointBolt(tx, *dir, "telemetry.db")
	}); err != nil {
		return err
	}
	if err := json.NewEncoder(out).Encode(metadata); err != nil {
		return err
	}
	if *dir != "" {
		// Keep both bbolt file locks through the warehouse snapshot.
		_, err = io.Copy(io.Discard, hold)
	}
	return err
}

func openCheckpointDB(path string) (*bolt.DB, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, errors.New("checkpoint requires an existing nonempty bbolt file")
	}
	return bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, Timeout: 10 * time.Second,
		OpenFile: func(name string, flags int, mode os.FileMode) (*os.File, error) {
			f, err := os.OpenFile(name, flags&^(os.O_CREATE|os.O_TRUNC), mode)
			if err != nil {
				return nil, err
			}
			actual, err := f.Stat()
			if err == nil && (!os.SameFile(info, actual) || actual.Size() == 0) {
				err = errors.New("checkpoint database changed while opening")
			}
			if err != nil {
				return nil, errors.Join(err, f.Close())
			}
			return f, nil
		}})
}

func validateCheckpointRuntime(tx *bolt.Tx) error {
	format, err := inspectRuntimeFormat(tx, strictRuntimeFormat)
	if err != nil {
		return err
	}
	if err := format.tickets.ForEach(func(key, value []byte) error {
		if _, err := decodeRuntimeTicket(value); err != nil {
			return err
		}
		if format.records.Bucket(key) == nil {
			return malformedRuntime("checkpoint ticket without a records bucket")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := format.validateConflicts(); err != nil {
		return err
	}
	return format.records.ForEach(func(key, value []byte) error {
		if value != nil || !replay.ValidID(string(key), 16) {
			return malformedRuntime("invalid checkpoint run entry")
		}
		// Missing or conflicting proof is legitimate evidence. Validate its
		// encoding and identity without interpreting or repairing the outcome.
		// Both metadata buckets have already been validated independently.
		run := runtimeRun{records: format.records.Bucket(key)}
		_, err := run.scan(context.Background(), string(key), true, nil)
		return err
	})
}

func writeCheckpointBolt(tx *bolt.Tx, dir, name string) error {
	var integrity error
	for err := range tx.Check() {
		if integrity == nil {
			integrity = err
		}
	}
	if integrity != nil || dir == "" {
		return integrity
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = tx.WriteTo(f)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
