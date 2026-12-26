//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package main

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func inheritRuntimeLockOwner(lock *os.File, path string) error {
	db, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // A new simulation will create its database under this UID.
	}
	if err != nil {
		return err
	}
	uid := int(db.Sys().(*syscall.Stat_t).Uid)
	if uid == os.Geteuid() {
		return nil
	}
	// Checkpoint capture can run as root against an existing non-root store.
	// Leave the lock usable by the original database owner after recovery.
	return lock.Chown(uid, -1)
}

func tryRuntimeLock(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
		return false, nil
	}
	return err == nil, err
}
