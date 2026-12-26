package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"runtime"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/storefence"
	bolt "go.etcd.io/bbolt"
)

func runReconciliationCommand(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("causalatch reconcile", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	path := flags.String("db", "", "existing runtime evidence database")
	run := flags.String("run", "", "original run ID")
	request := flags.String("request", "", "original mutation request record ID")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *path == "" || !replay.ValidID(*run, 16) || *request == "" || len(*request) > 256 {
		return errors.New("reconcile requires -db, -run and -request")
	}
	result, err := reconcileExisting(ctx, *path, *run, *request)
	return errors.Join(err, json.NewEncoder(out).Encode(result))
}

func reconcileExisting(ctx context.Context, path, run, request string) (reconciliationResult, error) {
	result := reconciliationResult{RunID: run, RequestID: request, Status: reconciliationUnknown}
	info, err := os.Lstat(path)
	if err != nil {
		return result, err
	}
	reader, err := openReconciliationDB(ctx, path, info, true)
	if err != nil {
		return result, err
	}
	var proof replay.MutationProof
	err = reader.View(func(tx *bolt.Tx) error {
		var err error
		_, proof, err = inspectReconciliation(ctx, tx, &result, nil)
		return err
	})
	if err = errors.Join(err, reader.Close()); err != nil || !proof.Eligible {
		return result, err
	}
	if err := storefence.CheckWriter(path); err != nil {
		return result, err
	}
	lease, err := lockRuntime(ctx, path, runtimeWriteBudget)
	if err != nil {
		return result, err
	}
	defer lease.Close()
	// Reopen the same file and repeat the proof under the write transaction.
	// The preflight is only a nonmutating reject/no-op path.
	writer, err := openReconciliationDB(ctx, path, info, false)
	if err != nil {
		return result, err
	}
	result, err = reconcileMutation(ctx, writer, run, request, time.Now)
	return result, errors.Join(err, writer.Close())
}

func openReconciliationDB(ctx context.Context, path string, identity os.FileInfo, readOnly bool) (*bolt.DB, error) {
	if !readOnly {
		if err := storefence.CheckWriter(path); err != nil {
			return nil, err
		}
	}
	if !identity.Mode().IsRegular() || identity.Size() == 0 {
		return nil, errors.New("reconciliation requires an existing, nonempty runtime database file")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wait := time.Second
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline))
		if wait <= 0 {
			return nil, context.DeadlineExceeded
		}
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{
		Timeout: wait, ReadOnly: readOnly,
		// Avoid bbolt's automatic freelist commit while opening an existing DB.
		NoFreelistSync: true,
		OpenFile: func(name string, flags int, mode os.FileMode) (*os.File, error) {
			file, err := os.OpenFile(name, flags&^(os.O_CREATE|os.O_TRUNC), mode)
			if err != nil {
				return nil, err
			}
			actual, err := file.Stat()
			if err == nil && (!actual.Mode().IsRegular() || actual.Size() == 0 || !os.SameFile(identity, actual)) {
				err = errors.New("runtime database file changed")
			}
			if err == nil && runtime.GOOS == "windows" && !readOnly && !stableWindowsMapping(actual.Size()) {
				err = errors.New("runtime database needs a non-resizing bbolt mapping; use its native platform")
			}
			if err != nil {
				return nil, errors.Join(err, file.Close())
			}
			return file, nil
		},
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if !readOnly {
		if err := storefence.CheckWriter(path); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	db.NoFreelistSync = false // Use normal freelist persistence on repair commit.
	return db, nil
}

// bbolt 1.4.3 truncates a writable Windows file to its rounded mapping size
// while opening it. Refuse that implicit change before a repair is proven.
func stableWindowsMapping(size int64) bool {
	const gib = 1 << 30
	if size <= gib {
		return size >= 32<<10 && size&(size-1) == 0
	}
	return size%gib == 0
}
