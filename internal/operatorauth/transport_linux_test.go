package operatorauth

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSocketPathAndPeerRejection(t *testing.T) {
	nearest := t.TempDir()
	owned := filepath.Join(nearest, "private")
	if err := os.Mkdir(owned, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(nearest, "link")
	if err := os.Symlink(owned, link); err != nil {
		t.Fatal(err)
	}
	owner, group := uint32(os.Geteuid()), uint32(os.Getegid())
	if fd, err := socketDirectory(link, 0700, owner, group); err == nil {
		unix.Close(fd)
		t.Fatal("accepted symlinked socket directory")
	}
	fd, err := socketDirectory(owned, 0700, owner, group)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	query := filepath.Join(owned, "query.sock")
	if err := os.Symlink("elsewhere", query); err != nil {
		t.Fatal(err)
	}
	if l, err := listenSocket(owned, fd, "query.sock", 0660, group); err == nil {
		l.Close()
		t.Fatal("replaced unexpected socket node")
	}
	if err := os.Remove(query); err != nil {
		t.Fatal(err)
	}
	l, err := listenSocket(owned, fd, "query.sock", 0660, group)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if duplicate, err := listenSocket(owned, fd, "query.sock", 0660, group); err == nil {
		duplicate.Close()
		t.Fatal("replaced live listener")
	}
	if reply := call(context.Background(), query, owner+1, Request{Operation: "check"}); reply.Status != Unavailable {
		t.Fatal("accepted untrusted server UID")
	}
}

func TestSocketFrameBound(t *testing.T) {
	from, to := net.Pipe()
	defer to.Close()
	go func() {
		defer from.Close()
		from.SetDeadline(time.Now().Add(time.Second))
		_, _ = from.Write([]byte{0, 0, 0x10, 1})
	}()
	to.SetReadDeadline(time.Now().Add(time.Second))
	var r Request
	if err := receive(to, &r); err != ErrState {
		t.Fatal("oversize frame not rejected", err)
	}
}
