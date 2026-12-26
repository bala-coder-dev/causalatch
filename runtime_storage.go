package main

import (
	"context"
	"errors"
	"os"
	"time"

	"causalatch/internal/storefence"
	bolt "go.etcd.io/bbolt"
)

const runtimeReadBudget = 300 * time.Millisecond
const runtimeWriteBudget = time.Second
const runtimeLockRetry = 5 * time.Millisecond

type runtimeUpdate func(context.Context, func(*bolt.Tx) error) error

// The lifecycle lock separates an admitted simulation or repair from a
// checkpoint without holding the bbolt writer lock between transactions.
func lockRuntime(ctx context.Context, path string, budget time.Duration) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockPath := path + ".runtime-writer"
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if errors.Is(err, os.ErrExist) {
		file, err = os.OpenFile(lockPath, os.O_RDWR, 0600)
	} else if err == nil {
		if err := inheritRuntimeLockOwner(file, path); err != nil {
			return nil, errors.Join(err, file.Close())
		}
	}
	if err != nil {
		return nil, err
	}
	named, err := os.Lstat(file.Name())
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	actual, err := file.Stat()
	if err != nil || !named.Mode().IsRegular() || !os.SameFile(named, actual) {
		return nil, errors.Join(errors.New("runtime ownership requires a regular lock file"), err, file.Close())
	}
	if err := waitRuntimeLock(ctx, budget, func() (bool, error) { return tryRuntimeLock(file) }); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func waitRuntimeLock(ctx context.Context, budget time.Duration, acquire func() (bool, error)) error {
	wait, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	ticker := time.NewTicker(runtimeLockRetry)
	defer ticker.Stop()
	for wait.Err() == nil {
		acquired, err := acquire()
		if err != nil {
			return err
		}
		if acquired {
			return wait.Err()
		}
		select {
		case <-wait.Done():
		case <-ticker.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return bolt.ErrTimeout
}

func openRuntimeBolt(ctx context.Context, path string, budget time.Duration, options bolt.Options) (*bolt.DB, error) {
	// bbolt treats zero as an infinite wait. A positive timeout below its
	// retry interval attempts the OS lock once, allowing cancellation here.
	options.Timeout = time.Nanosecond
	var db *bolt.DB
	err := waitRuntimeLock(ctx, budget, func() (bool, error) {
		var err error
		db, err = bolt.Open(path, 0600, &options)
		if errors.Is(err, bolt.ErrTimeout) {
			return false, nil
		}
		return err == nil, err
	})
	if err != nil && db != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, err
}

func beginRuntime(ctx context.Context, path string) (runtimeUpdate, *os.File, error) {
	if err := storefence.CheckWriter(path); err != nil {
		return nil, nil, err
	}
	lease, err := lockRuntime(ctx, path, runtimeWriteBudget)
	if err != nil {
		return nil, nil, err
	}
	// Establish the initial schema once. The existing fence checks also
	// linearize admission against a checkpoint starting during acquisition.
	var identity os.FileInfo
	db, err := openStoreContext(ctx, path, bolt.Options{OpenFile: func(name string, flags int, mode os.FileMode) (*os.File, error) {
		file, err := os.OpenFile(name, flags, mode)
		if err != nil {
			return nil, err
		}
		identity, err = file.Stat()
		if err != nil || !identity.Mode().IsRegular() {
			return nil, errors.Join(errors.New("runtime database must be a regular file"), err, file.Close())
		}
		return file, nil
	}})
	if err != nil {
		return nil, nil, errors.Join(err, lease.Close())
	}
	if err := db.Close(); err != nil {
		return nil, nil, errors.Join(err, lease.Close())
	}
	update := func(ctx context.Context, operation func(*bolt.Tx) error) error {
		db, err := openRuntimeBolt(ctx, path, runtimeWriteBudget, bolt.Options{
			OpenFile: func(name string, flags int, mode os.FileMode) (*os.File, error) {
				file, err := os.OpenFile(name, flags&^os.O_CREATE, mode)
				if err != nil {
					return nil, err
				}
				actual, err := file.Stat()
				if err == nil && (!os.SameFile(identity, actual) || actual.Size() == 0) {
					err = errors.New("runtime database file changed during simulation")
				}
				if err != nil {
					return nil, errors.Join(err, file.Close())
				}
				return file, nil
			},
		})
		if err != nil {
			return err
		}
		// Only lock acquisition is retried. A transaction is never replayed.
		err = db.Update(operation)
		return errors.Join(err, db.Close())
	}
	return update, lease, nil
}
