package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	bolt "go.etcd.io/bbolt"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestCheckpointPendingFixture(t *testing.T) {
	path := os.Getenv("CAUSALATCH_CHECKPOINT_SPOOL")
	if path == "" {
		t.Skip("Compose fixture")
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.View(func(tx *bolt.Tx) error {
		identity, err := InspectCheckpoint(tx, path)
		if err != nil {
			return err
		}
		if identity.Identities != 3 || identity.OutstandingSpans != 2 {
			t.Fatalf("unexpected spool fixture: %+v", identity)
		}
		_, data := tx.Bucket(spoolPending).Cursor().First()
		return os.WriteFile(os.Getenv("CAUSALATCH_CHECKPOINT_PENDING_ROW"), data[8:], 0600)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckpointRestoredPendingRetry(t *testing.T) {
	path := os.Getenv("CAUSALATCH_CHECKPOINT_RESTORED_SPOOL")
	if path == "" {
		t.Skip("Compose fixture")
	}
	if spool, err := OpenSpool(path); err == nil {
		spool.Close()
		t.Fatal("staged spool was writable")
	}
	// Test the ledger's admission rules on a disposable copy without a
	// delivery worker or access to either warehouse.
	copyPath := filepath.Join(t.TempDir(), "telemetry.db")
	if err := os.Chmod(filepath.Dir(copyPath), 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	spool, err := OpenSpool(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	before := observedCounts(t, spool)
	batch, err := spool.next()
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := bytes.Cut(batch.payload(), []byte{'\n'})
	var span Span
	if err := json.Unmarshal(line, &span); err != nil {
		t.Fatal(err)
	}
	if err := spool.admit(t.Context(), []Span{span}); err != nil {
		t.Fatal("restored ledger rejected an exact pending retry", err)
	}
	span.End++
	if err := spool.admit(t.Context(), []Span{span}); !errors.Is(err, errSpoolConflict) {
		t.Fatal("restored ledger accepted a conflicting retry", err)
	}
	if after := observedCounts(t, spool); before != after {
		t.Fatal("retry changed the restored pending overlap")
	}
}

func TestCheckpointMismatchFixture(t *testing.T) {
	path := os.Getenv("CAUSALATCH_CHECKPOINT_MISMATCH_SOURCE")
	if path == "" {
		t.Skip("Compose fixture")
	}
	spool, err := OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	// A definitive endpoint mismatch persists the marker without contacting
	// a replacement destination or modifying the original binding.
	if err := spool.PrepareDelivery(t.Context(), ClickHouse{URL: "http://different.invalid/"}); !errors.Is(err, errDestinationMismatch) {
		t.Fatal("failed to persist destination mismatch", err)
	}
}

func TestCheckpointRestoredMismatch(t *testing.T) {
	path := os.Getenv("CAUSALATCH_CHECKPOINT_MISMATCH_RESTORED")
	if path == "" {
		t.Skip("Compose fixture")
	}
	if spool, err := OpenSpool(path); err == nil {
		spool.Close()
		t.Fatal("staged mismatched spool was writable")
	} else if err.Error() != "store is fenced for checkpoint or investigation" {
		t.Fatal("staged spool must be blocked by its writer fence", err)
	}
	// Exercise admission on a disposable copy with writable permissions and no
	// fence. This isolates the persisted mismatch from the staged writer fence.
	copyPath := filepath.Join(t.TempDir(), "telemetry.db")
	if err := os.Chmod(filepath.Dir(copyPath), 0700); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", ".initialized"} {
		raw, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copyPath+suffix, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	spool, err := OpenSpool(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	before := observedCounts(t, spool)
	span := Span{TraceID: "abcdef0123456789abcdef0123456789", SpanID: "0000000000000004"}
	if err := spool.admit(t.Context(), []Span{span}); !errors.Is(err, errDestinationMismatch) {
		t.Fatal("persisted mismatch did not block new admission", err)
	}
	if before != observedCounts(t, spool) || !spool.mismatch.Load() {
		t.Fatal("rejected admission changed accounting or cleared mismatch")
	}
}

func testSpool(t testing.TB, limits spoolLimits) (*Spool, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "telemetry.db")
	s, err := openSpool(path, limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.bind(context.Background(), "test-destination"); err != nil {
		t.Fatal(err)
	}
	return s, path
}

func observedCounts(t testing.TB, s *Spool) spoolCounts {
	t.Helper()
	var counts spoolCounts
	if err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		counts, err = countsFrom(tx.Bucket(spoolMeta))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return counts
}

func TestDurableAdmissionPrivacyAndAtomicBatch(t *testing.T) {
	s, path := testSpool(t, durableLimits)
	request, _ := pair(t)
	scope := request.ResourceSpans[0].ScopeSpans[0]
	// Exercise deduplication after filtering, including a retry with a removed field.
	dupe := proto.CloneOf(scope.Spans[0])
	dupe.TraceState = marker
	scope.Spans = append(scope.Spans, dupe)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := NewDurableReceiver(s, logger)
	post := func() int {
		t.Helper()
		body, err := proto.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/x-protobuf")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	if status := post(); status != 200 {
		t.Fatal(status)
	}
	first := observedCounts(t, s)
	if first.identities != 2 || first.pendingSpans != 2 || first.pendingBytes == 0 {
		t.Fatal(first)
	}
	scope.Spans = scope.Spans[:2]
	newSpan := proto.CloneOf(scope.Spans[0])
	newSpan.SpanId = []byte("newspan1")
	conflict := proto.CloneOf(scope.Spans[1])
	conflict.EndTimeUnixNano++
	scope.Spans = []*trace.Span{newSpan, conflict}
	if status := post(); status != 400 {
		t.Fatal(status)
	}
	scope.Spans = []*trace.Span{newSpan, {}}
	if status := post(); status != 400 {
		t.Fatal(status)
	}
	if got := observedCounts(t, s); got != first {
		t.Fatal("partial admission", got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte(marker)) || !bytes.Contains(raw, []byte(`"operation_name":"chat"`)) {
		t.Fatal("spool privacy or preservation check failed", err)
	}
	reopened, err := OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := observedCounts(t, reopened); got != first {
		t.Fatal(got)
	}
	if err := reopened.bind(t.Context(), "different"); err == nil {
		t.Fatal("spool rebound")
	}
}

func TestSpoolConcurrentFirstAdmissionAndCapacity(t *testing.T) {
	s, _ := testSpool(t, spoolLimits{1, 1, 4096, durableLimits.fileBytes})
	a := Span{TraceID: "trace", SpanID: "one", End: 1}
	b := a
	b.End++
	var group sync.WaitGroup
	results := make(chan error, 2)
	for _, row := range []Span{a, b} {
		group.Go(func() { results <- s.admit(t.Context(), []Span{row}) })
	}
	group.Wait()
	x, y := <-results, <-results
	if !((x == nil && errors.Is(y, errSpoolConflict)) || (y == nil && errors.Is(x, errSpoolConflict))) {
		t.Fatalf("want one admission and one conflict, got %v and %v", x, y)
	}
	if x, y := s.admit(t.Context(), []Span{a}), s.admit(t.Context(), []Span{b}); !((x == nil && errors.Is(y, errSpoolConflict)) || (y == nil && errors.Is(x, errSpoolConflict))) {
		t.Fatal("duplicate retry at capacity did not succeed")
	}
	if err := s.admit(t.Context(), []Span{{TraceID: "trace", SpanID: "two"}}); !errors.Is(err, errSpoolFull) {
		t.Fatal(err)
	}
	if got := observedCounts(t, s); got.identities != 1 || got.pendingSpans != 1 {
		t.Fatal(got)
	}
}

func TestDurableInputSpanCapCountsDuplicates(t *testing.T) {
	s, _ := testSpool(t, durableLimits)
	request, _ := pair(t)
	scope := request.ResourceSpans[0].ScopeSpans[0]
	for len(scope.Spans) <= durableBatchSpans {
		scope.Spans = append(scope.Spans, scope.Spans[0])
	}
	body, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/x-protobuf")
	w := httptest.NewRecorder()
	NewDurableReceiver(s, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP(w, r)
	if w.Code != 400 || observedCounts(t, s).identities != 0 {
		t.Fatal(w.Code)
	}
}
