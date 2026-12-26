package telemetry

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	"google.golang.org/protobuf/proto"
)

func scrapeDurable(t testing.TB, handler http.Handler) string {
	t.Helper()
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if res.Code != http.StatusOK {
		t.Fatal("metric scrape failed", res.Code, res.Body.String())
	}
	return res.Body.String()
}

func metricValue(t testing.TB, body, name string) uint64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if value, ok := strings.CutPrefix(line, name+" "); ok {
			n, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				t.Fatal(name, err)
			}
			return n
		}
	}
	t.Fatalf("missing metric %s", name)
	return 0
}

func TestDurableObservabilityFaultsAndRestart(t *testing.T) {
	ctx := t.Context()
	var mode atomic.Int32
	const uuid = "e0239fcf-51eb-4bf4-8f5f-4361171881ee"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		phase, query := mode.Load(), req.URL.Query().Get("query")
		switch {
		case strings.HasPrefix(query, "SELECT toString(uuid)"):
			switch phase {
			case 1:
				http.Error(w, "private destination details", http.StatusServiceUnavailable)
			case 4:
				fmt.Fprintln(w, "503e79fa-ccfa-4ad2-bdce-032b0b62350f")
			default:
				fmt.Fprintln(w, uuid)
			}
		case strings.HasPrefix(query, "SELECT count()"):
			fmt.Fprintln(w, "0")
		case phase == 2:
			w.Header().Set("X-ClickHouse-Summary", `{"written_rows":"100"}`)
		case phase == 3:
			w.Header().Set("X-ClickHouse-Exception-Code", "27")
			http.Error(w, "private payload details", http.StatusBadRequest)
		default:
			w.Header().Set("X-ClickHouse-Summary", `{"written_rows":"1"}`)
		}
	}))
	defer upstream.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "telemetry.db")
	spool, err := OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = spool.Close() })
	dest := ClickHouse{URL: upstream.URL, Client: upstream.Client()}
	if err := spool.WaitForDelivery(ctx, dest, logger); err != nil {
		t.Fatal(err)
	}
	handler := NewDurableReceiver(spool, logger)
	check := func(stage string, expected map[string]uint64) {
		t.Helper()
		body := scrapeDurable(t, handler)
		for name, want := range expected {
			if got := metricValue(t, body, name); got != want {
				t.Fatalf("%s: %s=%d, want %d", stage, name, got, want)
			}
		}
		if strings.Contains(body, uuid) || strings.Contains(body, upstream.URL) || strings.Contains(body, "private") {
			t.Fatalf("metric scrape disclosed destination or payload details: %s", stage)
		}
		t.Log(stage, expected)
	}
	admit := func(id int) pendingBatch {
		t.Helper()
		if err := spool.admit(ctx, []Span{spoolTestRow(id)}); err != nil {
			t.Fatal(err)
		}
		batch, err := spool.next()
		if err != nil || batch.key == nil {
			t.Fatal("missing pending batch", err)
		}
		return batch
	}
	batch := admit(1)
	mode.Store(1)
	if err := spool.deliverBatch(ctx, dest, batch, logger); err == nil {
		t.Fatal("destination outage accepted")
	}
	check("outage", map[string]uint64{"causalatch_spool_pending_spans": 1, "causalatch_spans_stored_total": 0,
		"causalatch_spans_admitted_total": 1, `causalatch_delivery_retries_total{reason="destination"}`: 1})
	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusNoContent {
		t.Fatal("verified spool stopped accepting bounded outage buffering", health.Code)
	}
	mode.Store(2)
	if err := spool.deliverBatch(ctx, dest, batch, logger); err == nil {
		t.Fatal("ambiguous row count accepted")
	}
	check("ambiguous acknowledgement", map[string]uint64{"causalatch_spool_pending_spans": 1, "causalatch_spans_stored_total": 0,
		"causalatch_delivery_last_confirmed_timestamp_seconds": 0, `causalatch_delivery_retries_total{reason="uncertain_ack"}`: 1})
	mode.Store(0)
	if err := spool.deliverBatch(ctx, dest, batch, logger); err != nil {
		t.Fatal(err)
	}
	check("confirmed and dequeued", map[string]uint64{"causalatch_spool_pending_spans": 0, "causalatch_spans_stored_total": 1,
		"causalatch_delivery_recoveries_total": 1, `causalatch_delivery_state{state="ready"}`: 1})
	if err := spool.deliverBatch(ctx, dest, batch, logger); err == nil {
		t.Fatal("a confirmed response without a matching dequeue succeeded")
	}
	check("local dequeue failed", map[string]uint64{"causalatch_spans_stored_total": 1, `causalatch_delivery_retries_total{reason="spool"}`: 1})
	if err := spool.admit(ctx, []Span{spoolTestRow(1)}); err != nil {
		t.Fatal(err)
	}
	check("exact retry", map[string]uint64{"causalatch_spans_admitted_total": 1, "causalatch_spans_duplicate_total": 1})
	batch = admit(2)
	mode.Store(3)
	if err := spool.deliverBatch(ctx, dest, batch, logger); err != nil {
		t.Fatal(err)
	}
	check("quarantined", map[string]uint64{"causalatch_spool_pending_spans": 0, "causalatch_spool_quarantine_batches": 1,
		"causalatch_spool_quarantine_spans": 1, "causalatch_spool_quarantine_bytes": uint64(len(batch.payload())),
		"causalatch_spans_quarantined_total": 1, "causalatch_spans_stored_total": 1, "causalatch_delivery_recoveries_total": 1})
	pending := admit(3)
	if err := spool.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(spoolPendingTimes).Put(pending.key, binary.BigEndian.AppendUint64(nil, uint64(time.Now().Add(-time.Minute).UnixMilli())))
	}); err != nil {
		t.Fatal(err)
	}
	mode.Store(4)
	if err := spool.deliverBatch(ctx, dest, pending, logger); err == nil {
		t.Fatal("replacement destination accepted")
	}
	check("destination mismatch", map[string]uint64{"causalatch_spool_destination_mismatch": 1, "causalatch_spool_admission_headroom": 0,
		`causalatch_delivery_state{state="mismatch"}`: 1, "causalatch_spans_stored_total": 1})
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	spool, err = OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	handler = NewDurableReceiver(spool, logger)
	check("restart", map[string]uint64{"causalatch_spool_pending_spans": 1, "causalatch_spool_quarantine_spans": 1,
		"causalatch_spool_oldest_pending_known": 1, "causalatch_spans_stored_total": 0, "causalatch_spool_destination_mismatch": 1})
	if age := metricValue(t, scrapeDurable(t, handler), "causalatch_spool_oldest_pending_seconds"); age < 60 {
		t.Fatal("restart reset admission age", age)
	}
	mode.Store(0)
	if err := spool.WaitForDelivery(ctx, dest, logger); err != nil {
		t.Fatal(err)
	}
	if err := spool.deliverBatch(ctx, dest, pending, logger); err != nil {
		t.Fatal(err)
	}
	check("original destination and backlog recovered", map[string]uint64{"causalatch_spool_pending_spans": 0,
		"causalatch_spool_destination_mismatch": 0, "causalatch_spool_quarantine_spans": 1, "causalatch_spans_stored_total": 1})
}

func TestDurableObservabilityCapacity(t *testing.T) {
	limits := durableLimits
	limits.identities = 1
	spool, _ := testSpool(t, limits)
	if err := spool.admit(t.Context(), []Span{spoolTestRow(1)}); err != nil {
		t.Fatal(err)
	}
	handler := NewDurableReceiver(spool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	request, _ := pair(t)
	payload, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/x-protobuf")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatal("identity exhaustion did not reject admission", res.Code)
	}
	scrape := scrapeDurable(t, handler)
	if metricValue(t, scrape, "causalatch_spool_admission_headroom") != 0 ||
		metricValue(t, scrape, `causalatch_spool_admission_failures_total{reason="capacity"}`) != 1 ||
		metricValue(t, scrape, "causalatch_spool_identities") != 1 ||
		metricValue(t, scrape, "causalatch_spans_stored_total") != 0 {
		t.Fatal("capacity failure not visible or changed evidence", scrape)
	}
}

func TestDurableObservabilityLegacyQueue(t *testing.T) {
	spool, path := testSpool(t, durableLimits)
	for i := 1; i <= 2; i++ {
		if err := spool.admit(t.Context(), []Span{spoolTestRow(i)}); err != nil {
			t.Fatal(err)
		}
	}
	batch, err := spool.next()
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.finish(t.Context(), batch, true); err != nil {
		t.Fatal(err)
	}
	// Recreate the metadata layout of a previously deployed spool.
	if err := spool.db.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(spoolPendingTimes); err != nil {
			return err
		}
		return tx.Bucket(spoolMeta).Delete(spoolQuarantineCount)
	}); err != nil {
		t.Fatal(err)
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	scrape := scrapeDurable(t, NewDurableReceiver(reopened, slog.New(slog.NewTextHandler(io.Discard, nil))))
	if metricValue(t, scrape, "causalatch_spool_pending_spans") != 1 ||
		metricValue(t, scrape, "causalatch_spool_oldest_pending_known") != 0 ||
		metricValue(t, scrape, "causalatch_spool_quarantine_spans") != 1 {
		t.Fatal("legacy queue counts or unknown age misreported", scrape)
	}
}
