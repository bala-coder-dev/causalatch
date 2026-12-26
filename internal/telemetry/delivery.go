package telemetry

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	errPermanentPayload         = errors.New("ClickHouse permanently rejected filtered payload")
	errDestinationUnavailable   = errors.New("durable telemetry destination temporarily unavailable")
	errUncertainAcknowledgement = errors.New("uncertain durable telemetry insert acknowledgement")
)

// PrepareDelivery verifies the destination for this process and binds a new
// spool only to an empty table.
func (s *Spool) PrepareDelivery(ctx context.Context, dest ClickHouse) error {
	binding, err := s.destination()
	if err != nil {
		return err
	}
	if binding != "" {
		endpoint, uuid, ok := strings.Cut(binding, "\n")
		if !ok || !validTableUUID(uuid) {
			return errors.Join(errors.New("invalid stored telemetry destination binding"), s.markDestination(ctx, true))
		}
		if endpoint != dest.URL {
			return errors.Join(errDestinationMismatch, errors.New("telemetry spool is bound to a different endpoint"), s.markDestination(ctx, true))
		}
		return s.verifyDestination(ctx, dest, binding)
	}
	identity, err := dest.tableIdentity(ctx)
	if err != nil {
		return err
	}
	result, err := dest.deliveryQuery(ctx, "SELECT count() FROM (SELECT 1 FROM causalatch.spans LIMIT 1)", nil, 0)
	if err != nil {
		return err
	}
	if strings.TrimSpace(result) != "0" {
		return errors.New("a new telemetry spool requires an empty ClickHouse table")
	}
	binding = dest.URL + "\n" + identity
	if err := s.bind(ctx, binding); err != nil {
		return err
	}
	return s.verifyDestination(ctx, dest, binding)
}

// WaitForDelivery retries temporary startup outages before ingestion or
// delivery can start. A definitive mismatch fails startup.
func (s *Spool) WaitForDelivery(ctx context.Context, dest ClickHouse, logger *slog.Logger) error {
	for delay := 250 * time.Millisecond; ; delay = min(2*delay, 5*time.Second) {
		err := s.PrepareDelivery(ctx, dest)
		if !errors.Is(err, errDestinationUnavailable) {
			if err == nil {
				s.deliveryResult(ctx, deliveryDestination, nil, logger)
			}
			return err
		}
		logger.Warn("waiting for durable telemetry destination verification")
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func validTableUUID(uuid string) bool {
	if len(uuid) != 36 || uuid[8] != '-' || uuid[13] != '-' || uuid[18] != '-' || uuid[23] != '-' {
		return false
	}
	compact := strings.ReplaceAll(uuid, "-", "")
	var decoded [16]byte
	n, err := hex.Decode(decoded[:], []byte(compact))
	return err == nil && n == len(decoded) && decoded != [16]byte{}
}

func (dest ClickHouse) tableIdentity(ctx context.Context) (string, error) {
	value, err := dest.deliveryQuery(ctx, "SELECT toString(uuid) FROM system.tables WHERE database='causalatch' AND name='spans' AND engine='ReplacingMergeTree' AND sorting_key='trace_id, span_id' AND partition_key='cityHash64(trace_id) % 16' AND startsWith(engine_full, 'ReplacingMergeTree PARTITION BY')", nil, 0)
	if err != nil {
		return "", err
	}
	identity := strings.TrimSpace(value)
	if identity == "" || identity == "00000000-0000-0000-0000-000000000000" {
		return "", errDestinationMismatch
	}
	if !validTableUUID(identity) {
		return "", errors.New("invalid durable telemetry table identity response")
	}
	return identity, nil
}

func (s *Spool) verifyDestination(ctx context.Context, dest ClickHouse, binding string) error {
	identity, err := dest.tableIdentity(ctx)
	if errors.Is(err, errDestinationMismatch) || (err == nil && binding != dest.URL+"\n"+identity) {
		return errors.Join(errDestinationMismatch, s.markDestination(ctx, true))
	}
	if err != nil {
		return err
	}
	return s.markDestination(ctx, false)
}

func (dest ClickHouse) deliveryQuery(ctx context.Context, sql string, payload []byte, rows uint64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dest.URL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	q := req.URL.Query()
	q.Set("query", sql)
	q.Set("wait_end_of_query", "1")
	q.Set("async_insert", "0")
	req.URL.RawQuery = q.Encode()
	req.SetBasicAuth(dest.User, dest.Password)
	response, err := dest.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if payload != nil {
			return "", errUncertainAcknowledgement
		}
		return "", errDestinationUnavailable
	}
	defer response.Body.Close()
	exception := response.Header.Get("X-ClickHouse-Exception-Code")
	if response.StatusCode != http.StatusOK || exception != "" {
		// Quarantine only explicit payload parse/type errors. Schema, access and
		// availability failures remain retryable and keep the queue intact.
		if payload != nil && (exception == "27" || exception == "53" || exception == "117") {
			return "", errPermanentPayload
		}
		if payload != nil && response.StatusCode >= http.StatusInternalServerError {
			return "", errUncertainAcknowledgement
		}
		switch response.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusTooManyRequests:
			if payload != nil {
				return "", errUncertainAcknowledgement
			}
			return "", errDestinationUnavailable
		}
		return "", errors.New("durable telemetry destination rejected the query")
	}
	const responseLimit = 8192
	result, err := io.ReadAll(io.LimitReader(response.Body, responseLimit+1))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if payload != nil {
			return "", errUncertainAcknowledgement
		}
		return "", errDestinationUnavailable
	}
	if len(result) > responseLimit || response.Trailer.Get("X-ClickHouse-Exception-Code") != "" {
		if payload != nil {
			return "", errUncertainAcknowledgement
		}
		return "", errors.New("invalid durable telemetry response")
	}
	if payload != nil {
		var summary struct {
			Written uint64 `json:"written_rows,string"`
		}
		if len(result) != 0 || json.Unmarshal([]byte(response.Header.Get("X-ClickHouse-Summary")), &summary) != nil || summary.Written != rows {
			return "", errUncertainAcknowledgement
		}
	}
	return string(result), ctx.Err()
}

type pendingBatch struct{ key, record []byte }

func (b pendingBatch) spanCount() uint64 { return binary.BigEndian.Uint64(b.record[:8]) }
func (b pendingBatch) payload() []byte   { return b.record[8:] }

func (s *Spool) next() (pendingBatch, error) {
	var batch pendingBatch
	err := s.db.View(func(tx *bolt.Tx) error {
		key, record := tx.Bucket(spoolPending).Cursor().First()
		if key != nil {
			if !validBatchRecord(key, record) {
				return errors.New("invalid durable telemetry batch")
			}
			batch = pendingBatch{bytes.Clone(key), bytes.Clone(record)}
		}
		return nil
	})
	return batch, err
}

func (s *Spool) finish(ctx context.Context, b pendingBatch, quarantine bool) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		pending := tx.Bucket(spoolPending)
		if !bytes.Equal(pending.Get(b.key), b.record) {
			return errors.New("durable telemetry batch changed during delivery")
		}
		if times := tx.Bucket(spoolPendingTimes); times != nil {
			if err := times.Delete(b.key); err != nil {
				return err
			}
		}
		meta := tx.Bucket(spoolMeta)
		if quarantine {
			counts, err := quarantineFrom(meta, s.legacyQuarantine)
			if err != nil {
				return err
			}
			counts.add(b)
			if err := counts.put(meta); err != nil {
				return err
			}
			if err := tx.Bucket(spoolQuarantine).Put(b.key, b.record); err != nil {
				return err
			}
			return pending.Delete(b.key)
		}
		counts, err := countsFrom(meta)
		if err != nil {
			return err
		}
		if counts.pendingSpans < b.spanCount() || counts.pendingBytes < uint64(len(b.payload())) {
			return errors.New("invalid durable telemetry usage")
		}
		counts.pendingSpans -= b.spanCount()
		counts.pendingBytes -= uint64(len(b.payload()))
		if err := pending.Delete(b.key); err != nil {
			return err
		}
		return counts.put(meta)
	})
}

// Deliver runs the single worker until its context ends. A retry always
// sends the same bytes; the ledger is never removed by delivery.
func (s *Spool) Deliver(ctx context.Context, dest ClickHouse, logger *slog.Logger) {
	const initialBackoff = 250 * time.Millisecond
	idleProbe := time.NewTicker(5 * time.Second)
	defer idleProbe.Stop()
	backoff := initialBackoff
	for ctx.Err() == nil {
		batch, err := s.next()
		if err == nil && batch.key == nil {
			select {
			case <-ctx.Done():
				return
			case <-s.notify:
				continue
			case <-idleProbe.C:
				var binding string
				binding, err = s.destination()
				if err == nil {
					err = s.verifyDestination(ctx, dest, binding)
					s.deliveryResult(ctx, deliveryDestination, err, logger)
				} else {
					s.deliveryResult(ctx, deliverySpool, err, logger)
				}
			}
		} else if err == nil {
			err = s.deliverBatch(ctx, dest, batch, logger)
		} else {
			s.deliveryResult(ctx, deliverySpool, err, logger)
		}
		if err == nil {
			backoff = initialBackoff
			continue
		}
		if ctx.Err() != nil {
			return
		}
		reason := deliveryNames[s.metrics.state.Load()]
		if errors.Is(err, errDestinationMismatch) {
			reason = "destination identity changed; admission blocked"
		}
		logger.Warn("durable telemetry delivery retry", "reason", reason)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(10*time.Second, 2*backoff)
	}
}

func (s *Spool) deliverBatch(ctx context.Context, dest ClickHouse, batch pendingBatch, logger *slog.Logger) (err error) {
	failure := deliverySpool
	quarantined := false
	defer func() {
		if !quarantined {
			s.deliveryResult(ctx, failure, err, logger)
		}
	}()
	binding, err := s.destination()
	if err != nil {
		return err
	}
	failure = deliveryDestination
	if err := s.verifyDestination(ctx, dest, binding); err != nil {
		return err
	}
	_, err = dest.deliveryQuery(ctx, "INSERT INTO causalatch.spans FORMAT JSONEachRow", batch.payload(), batch.spanCount())
	quarantine := errors.Is(err, errPermanentPayload)
	if err != nil && !quarantine {
		return err
	}
	failure = deliverySpool
	if err := s.finish(ctx, batch, quarantine); err != nil {
		return err
	}
	if quarantine {
		quarantined = true
		s.metrics.lastActivity.Store(time.Now().Unix())
		s.metrics.quarantined.Add(batch.spanCount())
		logger.Error("durable telemetry quarantined", "spans", batch.spanCount(), "reason", "destination payload rejection")
	} else {
		// Only a confirmed insert followed by a successful synced dequeue
		// can advance the operator-facing delivery count.
		s.metrics.delivered.Add(batch.spanCount())
		s.metrics.lastDelivery.Store(time.Now().Unix())
	}
	return nil
}
