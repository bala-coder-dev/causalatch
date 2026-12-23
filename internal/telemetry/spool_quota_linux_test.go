package telemetry

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"unsafe"

	collect "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

func TestDurableDedicatedFilesystemQuota(t *testing.T) {
	const dir = "/disk/spool"
	const uid = 65532
	switch os.Getenv("CAUSALATCH_GUEST_STAGE") {
	case "quota":
		if err := os.Chown(dir, uid, uid); err != nil {
			t.Fatal(err)
		}
		// Linux Q_SETQUOTA for the unprivileged service UID on the dedicated
		// ext4 device. The kernel's block quota ABI counts units of 1 KiB.
		const setUserQuota = 0x800008 << 8
		limits := struct {
			BlockHard, BlockSoft, Space, InodeHard, InodeSoft, Inodes, BlockTime, InodeTime uint64
			Valid                                                                           uint32
		}{BlockHard: 256, Valid: 1}
		device, err := unix.BytePtrFromString("/dev/vda")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, errno := unix.Syscall6(unix.SYS_QUOTACTL, setUserQuota, uintptr(unsafe.Pointer(device)), uid,
			uintptr(unsafe.Pointer(&limits)), 0, 0); errno != 0 {
			t.Fatal("could not impose filesystem quota", errno)
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.v", "-test.run=^TestDurableDedicatedFilesystemQuota$")
		cmd.Env = append(os.Environ(), "CAUSALATCH_GUEST_STAGE=quota-client")
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("quota client failed: %v\n%s", err, out)
		} else {
			fmt.Print(string(out))
		}
		fmt.Println("CAUSALATCH_GUEST_OK_quota")
	case "quota-client":
		testQuotaAdmission(t, dir)
	default:
		t.Skip("requires the quota-enabled ext4 guest")
	}
}

func testQuotaAdmission(t *testing.T, dir string) {
	// Prove the filesystem has free space and the kernel independently denies
	// writes at the configured quota, even without bbolt or application limits.
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil || uint64(fs.Bsize)*fs.Bavail < 10<<20 {
		t.Fatal("quota fixture requires free space outside the user's quota", err)
	}
	probe, err := os.OpenFile(filepath.Join(dir, "probe"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := probe.Write(make([]byte, 512<<10))
	if err := errors.Join(writeErr, probe.Sync(), probe.Close()); !errors.Is(err, unix.EDQUOT) {
		t.Fatal("independent filesystem probe did not return EDQUOT", err)
	}
	if err := os.Remove(probe.Name()); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "telemetry.db")
	s, err := OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.bind(t.Context(), "quota-test-binding"); err != nil {
		t.Fatal(err)
	}
	request, _ := pair(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	post := func(spool *Spool, payload *collect.ExportTraceServiceRequest) int {
		t.Helper()
		body, err := proto.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/x-protobuf")
		w := httptest.NewRecorder()
		NewDurableReceiver(spool, logger).ServeHTTP(w, r)
		return w.Code
	}
	if got := post(s, request); got != http.StatusOK {
		t.Fatal("initial admission failed", got)
	}
	large := proto.CloneOf(request)
	scope := large.ResourceSpans[0].ScopeSpans[0]
	template := scope.Spans[0]
	scope.Spans = nil
	var blocked bool
	for batch := range 12 {
		scope.Spans = make([]*trace.Span, durableBatchSpans)
		for i := range scope.Spans {
			span := proto.CloneOf(template)
			span.SpanId = binary.BigEndian.AppendUint64(nil, uint64(1+batch*len(scope.Spans)+i))
			scope.Spans[i] = span
		}
		before := observedCounts(t, s)
		switch got := post(s, large); got {
		case http.StatusOK:
			continue
		case http.StatusServiceUnavailable:
			rows, rejected := normalizeBatch(large, true)
			if rejected != 0 {
				t.Fatal("quota fixture contains invalid spans", rejected)
			}
			if err := s.admit(t.Context(), rows); !errors.Is(err, unix.EDQUOT) {
				t.Fatal("spool failed for a reason other than the filesystem quota", err)
			}
			if got := observedCounts(t, s); got != before {
				t.Fatal("quota failure partially admitted evidence", got)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenSpool(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if got := observedCounts(t, reopened); got != before || post(reopened, request) != http.StatusOK {
				t.Fatal("acknowledged evidence did not survive quota exhaustion", got)
			}
			t.Logf("kernel EDQUOT confirmed on dedicated filesystem; receiver returned %d with %d identities preserved", http.StatusServiceUnavailable, before.identities)
			blocked = true
		default:
			t.Fatal("unexpected quota admission response", got)
		}
		break
	}
	if !blocked {
		t.Fatal("receiver never hit the filesystem quota")
	}
}
