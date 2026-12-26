package operatorauth

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func lockAnchor(path string) (*os.File, error) {
	owner := uint32(os.Geteuid())
	fd, err := socketDirectory(filepath.Dir(path), 0700, owner, uint32(os.Getegid()))
	if err != nil {
		return nil, ErrState
	}
	defer unix.Close(fd)
	lock, err := unix.Openat(fd, ".authority.lock", unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, ErrState
	}
	var st unix.Stat_t
	if unix.Fstat(lock, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0777 != 0600 || st.Uid != owner || unix.Flock(lock, unix.LOCK_EX|unix.LOCK_NB) != nil {
		unix.Close(lock)
		return nil, ErrState
	}
	return os.NewFile(uintptr(lock), "operator anchor lock"), nil
}
