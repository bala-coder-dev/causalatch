package telemetry

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	spoolPendingTimes    = []byte("pending_admission_times")
	spoolQuarantineCount = []byte("quarantine_counts")
)

type deliveryState uint32

const (
	deliveryStarting deliveryState = iota
	deliveryReady
	deliveryDestination
	deliveryMismatch
	deliveryUncertain
	deliverySpool
	deliveryStateCount
)

var deliveryNames = [...]string{"starting", "ready", "destination", "mismatch", "uncertain_ack", "spool"}
var admissionNames = [...]string{"capacity", "mismatch", "conflict", "invalid_batch", "spool"}

type durableMetrics struct {
	admitted, duplicates, delivered, quarantined, recoveries atomic.Uint64
	lastDelivery, lastActivity                               atomic.Int64
	state                                                    atomic.Uint32
	retries                                                  [deliveryStateCount]atomic.Uint64
	admissionFailures                                        [len(admissionNames)]atomic.Uint64
}

func (m *durableMetrics) admissionFailure(err error) {
	switch {
	case errors.Is(err, errSpoolFull):
		m.admissionFailures[0].Add(1)
	case errors.Is(err, errDestinationMismatch):
		m.admissionFailures[1].Add(1)
	case errors.Is(err, errSpoolConflict):
		m.admissionFailures[2].Add(1)
	case errors.Is(err, errSpoolBatch):
		m.admissionFailures[3].Add(1)
	default:
		m.admissionFailures[4].Add(1)
	}
}

func (s *Spool) deliveryResult(ctx context.Context, failure deliveryState, err error, logger *slog.Logger) {
	if ctx.Err() != nil {
		return
	}
	state := deliveryReady
	if err != nil {
		state = failure
		if errors.Is(err, errDestinationMismatch) {
			state = deliveryMismatch
		} else if errors.Is(err, errUncertainAcknowledgement) {
			state = deliveryUncertain
		}
		s.metrics.retries[state].Add(1)
	}
	s.metrics.lastActivity.Store(time.Now().Unix())
	previous := deliveryState(s.metrics.state.Swap(uint32(state)))
	if state == deliveryReady && previous >= deliveryDestination {
		s.metrics.recoveries.Add(1)
		logger.Info("durable telemetry delivery recovered", "previous_reason", deliveryNames[previous])
	}
}

// Keep optional observation data separate from the delivery payload and its
// identity digest. Older pending batches have no recorded admission time.
func recordPendingTime(tx *bolt.Tx, key []byte) error {
	at := time.Now().UnixMilli()
	if at <= 0 {
		return nil
	}
	times, err := tx.CreateBucketIfNotExists(spoolPendingTimes)
	if err != nil {
		return err
	}
	return times.Put(key, binary.BigEndian.AppendUint64(nil, uint64(at)))
}

type quarantineCounts struct{ batches, spans, bytes uint64 }

func (q *quarantineCounts) add(batch pendingBatch) {
	q.batches++
	q.spans += batch.spanCount()
	q.bytes += uint64(len(batch.payload()))
}

func quarantineFrom(meta *bolt.Bucket, legacy quarantineCounts) (quarantineCounts, error) {
	raw := meta.Get(spoolQuarantineCount)
	if raw == nil {
		return legacy, nil
	}
	if len(raw) != 24 {
		return quarantineCounts{}, errors.New("invalid telemetry spool quarantine counters")
	}
	return quarantineCounts{binary.BigEndian.Uint64(raw), binary.BigEndian.Uint64(raw[8:]), binary.BigEndian.Uint64(raw[16:])}, nil
}

func (q quarantineCounts) put(meta *bolt.Bucket) error {
	var raw [24]byte
	binary.BigEndian.PutUint64(raw[0:8], q.batches)
	binary.BigEndian.PutUint64(raw[8:16], q.spans)
	binary.BigEndian.PutUint64(raw[16:24], q.bytes)
	return meta.Put(spoolQuarantineCount, raw[:])
}

type queueMetrics struct {
	retained   spoolCounts
	quarantine quarantineCounts
	fileBytes  uint64
	oldestMS   int64
}

func (s *Spool) queueMetrics() (queueMetrics, error) {
	var snapshot queueMetrics
	err := s.db.View(func(tx *bolt.Tx) error {
		meta := tx.Bucket(spoolMeta)
		counts, err := countsFrom(meta)
		if err != nil {
			return err
		}
		quarantine, err := quarantineFrom(meta, s.legacyQuarantine)
		if err != nil {
			return err
		}
		if quarantine.spans > counts.pendingSpans || quarantine.bytes > counts.pendingBytes {
			return errors.New("invalid telemetry spool queue metrics")
		}
		snapshot.retained = counts
		snapshot.quarantine = quarantine
		snapshot.fileBytes = uint64(tx.Size())
		oldest, _ := tx.Bucket(spoolPending).Cursor().First()
		if times := tx.Bucket(spoolPendingTimes); oldest != nil && times != nil {
			if raw := times.Get(oldest); len(raw) == 8 {
				snapshot.oldestMS = int64(binary.BigEndian.Uint64(raw))
			}
		}
		return nil
	})
	return snapshot, err
}

func (r *Receiver) serveMetrics(w http.ResponseWriter, req *http.Request) {
	var body strings.Builder
	stored := r.stored.Load()
	if s := r.spool; s != nil {
		// A single scrape can inspect local metadata without sharing admission
		// slots or scanning outstanding payloads or the identity ledger.
		if !r.scraping.CompareAndSwap(false, true) {
			http.Error(w, "telemetry metrics busy", http.StatusServiceUnavailable)
			return
		}
		defer r.scraping.Store(false)
		queue, err := s.queueMetrics()
		if err != nil || req.Context().Err() != nil {
			http.Error(w, "telemetry metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		stored = s.metrics.delivered.Load()
		now := time.Now()
		knownAge := queue.oldestMS > 0 && queue.oldestMS <= now.UnixMilli()
		age := int64(0)
		if knownAge {
			age = (now.UnixMilli() - queue.oldestMS) / 1000
		}
		headroom := !s.mismatch.Load() && queue.retained.identities < s.limits.identities &&
			queue.retained.pendingSpans < s.limits.pendingSpans && queue.retained.pendingBytes < s.limits.pendingBytes && queue.fileBytes < s.limits.fileBytes
		fmt.Fprintf(&body, "causalatch_spool_identities %d\ncausalatch_spool_identity_limit %d\n", queue.retained.identities, s.limits.identities)
		fmt.Fprintf(&body, "causalatch_spool_pending_spans %d\ncausalatch_spool_pending_bytes %d\n", queue.retained.pendingSpans-queue.quarantine.spans, queue.retained.pendingBytes-queue.quarantine.bytes)
		fmt.Fprintf(&body, "causalatch_spool_quarantine_batches %d\ncausalatch_spool_quarantine_spans %d\ncausalatch_spool_quarantine_bytes %d\n", queue.quarantine.batches, queue.quarantine.spans, queue.quarantine.bytes)
		fmt.Fprintf(&body, "causalatch_spool_retained_span_limit %d\ncausalatch_spool_retained_byte_limit %d\ncausalatch_spool_high_water_bytes %d\ncausalatch_spool_file_limit_bytes %d\n", s.limits.pendingSpans, s.limits.pendingBytes, queue.fileBytes, s.limits.fileBytes)
		fmt.Fprintf(&body, "causalatch_spool_oldest_pending_known %d\ncausalatch_spool_oldest_pending_seconds %d\ncausalatch_spool_admission_headroom %d\ncausalatch_spool_destination_mismatch %d\n", gauge(knownAge), age, gauge(headroom), gauge(s.mismatch.Load()))
		fmt.Fprintf(&body, "causalatch_spans_admitted_total %d\ncausalatch_spans_duplicate_total %d\ncausalatch_spans_quarantined_total %d\n", s.metrics.admitted.Load(), s.metrics.duplicates.Load(), s.metrics.quarantined.Load())
		fmt.Fprintf(&body, "causalatch_delivery_recoveries_total %d\ncausalatch_delivery_last_confirmed_timestamp_seconds %d\ncausalatch_delivery_last_activity_timestamp_seconds %d\n", s.metrics.recoveries.Load(), s.metrics.lastDelivery.Load(), s.metrics.lastActivity.Load())
		state := s.metrics.state.Load()
		for i, name := range deliveryNames {
			fmt.Fprintf(&body, "causalatch_delivery_state{state=%q} %d\n", name, gauge(state == uint32(i)))
			if deliveryState(i) >= deliveryDestination {
				fmt.Fprintf(&body, "causalatch_delivery_retries_total{reason=%q} %d\n", name, s.metrics.retries[i].Load())
			}
		}
		for i, name := range admissionNames {
			fmt.Fprintf(&body, "causalatch_spool_admission_failures_total{reason=%q} %d\n", name, s.metrics.admissionFailures[i].Load())
		}
	}
	fmt.Fprintf(&body, "causalatch_spans_stored_total %d\ncausalatch_spans_rejected_total %d\ncausalatch_ingestion_failures_total %d\n", stored, r.rejected.Load(), r.failures.Load())
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = w.Write([]byte(body.String()))
}

func gauge(value bool) int {
	if value {
		return 1
	}
	return 0
}
