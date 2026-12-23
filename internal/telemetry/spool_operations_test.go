package telemetry

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	"google.golang.org/protobuf/proto"
)

func TestDurableLedgerGrowth(t *testing.T) {
	if os.Getenv("CAUSALATCH_LEDGER_BENCH") != "1" {
		t.Skip("set CAUSALATCH_LEDGER_BENCH=1 for the million-identity measurement")
	}
	s, path := testSpool(t, durableLimits)
	rows := make([]Span, durableBatchSpans)
	start := time.Now()
	var admitted int
	for _, checkpoint := range []int{100_000, 500_000, 1_000_000} {
		for admitted < checkpoint {
			count := min(len(rows), checkpoint-admitted)
			for i := range rows[:count] {
				rows[i] = Span{TraceID: fmt.Sprintf("%032x", admitted+i+1), SpanID: "0000000000000001", Service: "fixture", Name: "chat", Start: 1, End: 2}
			}
			if err := s.admit(t.Context(), rows[:count]); err != nil {
				t.Fatal(err)
			}
			batch, err := s.next()
			if err != nil || batch.key == nil {
				t.Fatal("missing admitted batch", err)
			}
			// Isolate spool growth by modeling an immediate verified delivery.
			if err := s.finish(t.Context(), batch, false); err != nil {
				t.Fatal(err)
			}
			admitted += count
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		var pageBytes int64
		if err := s.db.View(func(tx *bolt.Tx) error { pageBytes = tx.Size(); return nil }); err != nil {
			t.Fatal(err)
		}
		if got := observedCounts(t, s); got.identities != uint64(checkpoint) || got.pendingSpans != 0 || got.pendingBytes != 0 {
			t.Fatal(got)
		}
		t.Logf("identities=%d file_bytes=%d page_high_water_bytes=%d elapsed=%s", checkpoint, info.Size(), pageBytes, time.Since(start).Round(time.Millisecond))
	}
	if err := s.admit(t.Context(), []Span{rows[0]}); err != nil {
		t.Fatal("identical retry at hard capacity", err)
	}
	if err := s.admit(t.Context(), []Span{{TraceID: "00000000000000000000000000000001", SpanID: "0000000000000002"}}); err != errSpoolFull {
		t.Fatal("new admission beyond hard capacity", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopenStart := time.Now()
	reopened, err := OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := observedCounts(t, reopened); got != (spoolCounts{identities: 1_000_000}) {
		t.Fatal(got)
	}
	t.Logf("validated reopen with 1000000 identities elapsed=%s", time.Since(reopenStart).Round(time.Millisecond))
}

// The hypervisor controls the power cut from outside the guest after reading
// the serial receipt. There is no guest shutdown or post-admission sync.
func TestDurableGuestPowerLoss(t *testing.T) {
	stage := os.Getenv("CAUSALATCH_GUEST_STAGE")
	switch stage {
	case "before", "after", "recover-before", "recover-after":
	default:
		t.Skip("requires the disposable host-crash VM")
	}
	path := filepath.Join("/disk", "spool", "telemetry.db")
	s, err := OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const binding = "guest-durable-fixture"
	switch stage {
	case "before", "after":
		if err := s.bind(t.Context(), binding); err != nil {
			t.Fatal(err)
		}
		if stage == "before" {
			tx, err := s.db.Begin(true)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := tx.Bucket(spoolLedger).Put([]byte("uncommitted"), []byte("marker")); err != nil {
				t.Fatal(err)
			}
		} else {
			request, _ := pair(t)
			body, err := proto.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/x-protobuf")
			w := httptest.NewRecorder()
			NewDurableReceiver(s, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
		}
		fmt.Printf("CAUSALATCH_GUEST_CUT_%s\n", stage)
		time.Sleep(time.Minute)
		t.Fatal("hypervisor did not cut power before the timeout")
	case "recover-before", "recover-after":
		if got, err := s.destination(); err != nil || got != binding {
			t.Fatal("persisted destination binding missing", got, err)
		}
		want := uint64(0)
		if stage == "recover-after" {
			want = 2
		}
		if got := observedCounts(t, s); got.identities != want || got.pendingSpans != want {
			t.Fatal(got)
		}
		if err := s.db.View(func(tx *bolt.Tx) error {
			if tx.Bucket(spoolLedger).Get([]byte("uncommitted")) != nil {
				t.Fatal("uncommitted ledger entry survived")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if want != 0 {
			batch, err := s.next()
			if err != nil || batch.key == nil || batch.spanCount() != want || bytes.Contains(batch.payload(), []byte(marker)) {
				t.Fatal("acknowledged filtered payload missing after reboot", err)
			}
		}
		fmt.Printf("CAUSALATCH_GUEST_OK_%s\n", stage)
	default:
		t.Fatal("invalid guest stage")
	}
}
