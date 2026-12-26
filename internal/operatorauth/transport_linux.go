package operatorauth

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const frameLimit = 4096

func send(conn io.Writer, value any) error {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > frameLimit {
		return ErrState
	}
	var frame [4]byte
	binary.BigEndian.PutUint32(frame[:], uint32(len(raw)))
	if _, err = conn.Write(frame[:]); err != nil {
		return err
	}
	_, err = conn.Write(raw)
	return err
}

func receive(conn io.Reader, value any) error {
	var frame [4]byte
	if _, err := io.ReadFull(conn, frame[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(frame[:])
	if size == 0 || size > frameLimit {
		return ErrState
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(conn, raw); err != nil {
		return err
	}
	return decode(raw, value)
}

func uid(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var sockErr error
	if err = raw.Control(func(fd uintptr) { cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return 0, err
	}
	if sockErr != nil || cred == nil {
		return 0, ErrState
	}
	return cred.Uid, nil
}

func call(ctx context.Context, path string, expected uint32, req Request) Reply {
	failed := Reply{Status: Unavailable}
	d := net.Dialer{Timeout: time.Second}
	stream, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return failed
	}
	defer stream.Close()
	conn := stream.(*net.UnixConn)
	who, err := uid(conn)
	if err != nil || who != expected {
		return failed
	}
	deadline := time.Now().Add(4 * time.Second)
	if bound, ok := ctx.Deadline(); ok && bound.Before(deadline) {
		deadline = bound
	}
	if conn.SetDeadline(deadline) != nil {
		return failed
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var reply Reply
	if send(conn, req) != nil || receive(conn, &reply) != nil {
		return failed
	}
	return reply
}

func socketDirectory(path string, mode uint32, owner, group uint32) (int, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return -1, ErrState
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_DIRECTORY | unix.O_RDONLY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Uid != owner || st.Gid != group || st.Mode&0777 != mode {
		unix.Close(fd)
		return -1, ErrState
	}
	return fd, nil
}

func listenSocket(dir string, fd int, name string, mode uint32, group uint32) (*net.UnixListener, error) {
	var info unix.Stat_t
	err := unix.Fstatat(fd, name, &info, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		if info.Mode&unix.S_IFMT != unix.S_IFSOCK || info.Uid != uint32(os.Geteuid()) ||
			info.Gid != group || info.Mode&0777 != mode {
			return nil, ErrState
		}
		existing, dialErr := net.DialTimeout("unix", filepath.Join(dir, name), 200*time.Millisecond)
		if dialErr == nil {
			existing.Close()
			return nil, ErrState
		}
		if !errors.Is(dialErr, unix.ECONNREFUSED) {
			return nil, ErrState
		}
		if err = unix.Unlinkat(fd, name, 0); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, name), Net: "unix"})
	if err != nil {
		return nil, err
	}
	if unix.Fchownat(fd, name, -1, int(group), unix.AT_SYMLINK_NOFOLLOW) != nil || unix.Fchmodat(fd, name, mode, 0) != nil {
		l.Close()
		return nil, ErrState
	}
	return l, nil
}

func Serve(ctx context.Context, a *Authority, c SocketConfig) error {
	owner := uint32(os.Geteuid())
	if owner == 0 || c.ConsoleUID == 0 || c.ConsoleUID == owner ||
		owner == ^uint32(0) || c.PublicDir == c.AdminDir {
		return ErrState
	}
	pub, err := socketDirectory(c.PublicDir, 0750, owner, c.ConsoleGID)
	if err != nil {
		return fmt.Errorf("operator public socket directory: %w", err)
	}
	defer unix.Close(pub)
	admin, err := socketDirectory(c.AdminDir, 0700, owner, uint32(os.Getegid()))
	if err != nil {
		return fmt.Errorf("operator administrative socket directory: %w", err)
	}
	defer unix.Close(admin)
	type endpoint struct {
		listener *net.UnixListener
		accepted uint32
		cap      int
		kind     string
	}
	var endpoints []endpoint
	defer func() {
		for _, ep := range endpoints {
			ep.listener.Close()
		}
	}()
	for _, spec := range []struct {
		dir               string
		fd                int
		name              string
		mode, group, peer uint32
		cap               int
		kind              string
	}{
		{c.PublicDir, pub, "query.sock", 0660, c.ConsoleGID, c.ConsoleUID, 64, "query"},
		{c.PublicDir, pub, "login.sock", 0660, c.ConsoleGID, c.ConsoleUID, 8, "login"},
		{c.AdminDir, admin, "admin.sock", 0600, uint32(os.Getegid()), 0, 4, "admin"},
	} {
		l, err := listenSocket(spec.dir, spec.fd, spec.name, spec.mode, spec.group)
		if err != nil {
			return fmt.Errorf("operator %s socket: %w", spec.kind, err)
		}
		endpoints = append(endpoints, endpoint{l, spec.peer, spec.cap, spec.kind})
	}
	var loops, peers sync.WaitGroup
	failed := make(chan error, len(endpoints))
	for _, ep := range endpoints {
		loops.Go(func() {
			slots := make(chan struct{}, ep.cap)
			for {
				stream, err := ep.listener.AcceptUnix()
				if err != nil {
					failed <- err
					return
				}
				who, err := uid(stream)
				if err != nil || who != ep.accepted {
					stream.Close()
					continue
				}
				select {
				case slots <- struct{}{}:
					peers.Go(func() {
						defer func() { <-slots; stream.Close() }()
						stream.SetReadDeadline(time.Now().Add(time.Second))
						var r Request
						if receive(stream, &r) != nil {
							return
						}
						reply := Reply{Status: BadRequest}
						switch ep.kind {
						case "admin":
							reply.Status = a.Change(who, r.Operation, r.Name, r.Password)
						case "login":
							if r.Operation == "login" {
								reply.Status, reply.Token = a.Login(r.Name, r.Password, r.Source, r.Token)
							}
						case "query":
							switch r.Operation {
							case "check":
								reply.Status = a.Check(r.Token)
							case "logout":
								reply.Status = a.Logout(r.Token)
							}
						}
						stream.SetWriteDeadline(time.Now().Add(time.Second))
						_ = send(stream, reply)
					})
				default:
					stream.Close()
				}
			}
		})
	}
	select {
	case <-ctx.Done():
		err = nil
	case err = <-failed:
	}
	for _, ep := range endpoints {
		ep.listener.Close()
	}
	loops.Wait()
	peers.Wait()
	return err
}
