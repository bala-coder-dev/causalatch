package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"sync/atomic"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	code "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type Store interface {
	Insert(context.Context, []Span) error
	Ping(context.Context) error
}

type Receiver struct {
	store                      Store
	spool                      *Spool
	logger                     *slog.Logger
	stored, rejected, failures atomic.Uint64
	slots                      chan struct{}
}

func NewReceiver(store Store, logger *slog.Logger) http.Handler {
	return newReceiver(store, nil, logger)
}

func NewDurableReceiver(spool *Spool, logger *slog.Logger) http.Handler {
	return newReceiver(nil, spool, logger)
}

func newReceiver(store Store, spool *Spool, logger *slog.Logger) http.Handler {
	r := &Receiver{store: store, spool: spool, logger: logger, slots: make(chan struct{}, 4)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/traces", r.export)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, req *http.Request) {
		if spool != nil {
			if binding, err := spool.destination(); err != nil || binding == "" || spool.mismatch.Load() {
				http.Error(w, "spool unavailable", 503)
				return
			}
		} else if err := store.Ping(req.Context()); err != nil {
			http.Error(w, "storage unavailable", 503)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "causalatch_spans_stored_total %d\ncausalatch_spans_rejected_total %d\ncausalatch_ingestion_failures_total %d\n", r.stored.Load(), r.rejected.Load(), r.failures.Load())
	})
	return mux
}

func (r *Receiver) export(w http.ResponseWriter, req *http.Request) {
	content, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	switch content {
	case "application/x-protobuf", "application/json":
	default:
		http.Error(w, "unsupported content type", 415)
		return
	}
	encode := proto.Marshal
	decode := proto.Unmarshal
	if content == "application/json" {
		encode = protojson.Marshal
		decode = protojson.Unmarshal
	}
	write := func(status int, message proto.Message) {
		body, err := encode(message)
		if err != nil {
			http.Error(w, "encoding failed", 500)
			return
		}
		w.Header().Set("Content-Type", content)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		r.failures.Add(1)
		write(503, &code.Status{Code: 14, Message: "ingestion busy"})
		return
	}
	if enc := req.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		write(415, &code.Status{Code: 3, Message: "unsupported content encoding"})
		return
	}
	const maxBody = 4 << 20
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBody))
	var payload collector.ExportTraceServiceRequest
	if err != nil || decode(body, &payload) != nil {
		r.failures.Add(1)
		r.logger.Warn("OTLP request rejected", "reason", "invalid or oversized body")
		write(400, &code.Status{Code: 3, Message: "invalid or oversized OTLP body"})
		return
	}
	if r.spool != nil {
		count := 0
		for _, resource := range payload.GetResourceSpans() {
			for _, scope := range resource.GetScopeSpans() {
				count += len(scope.GetSpans())
				if count > durableBatchSpans {
					r.failures.Add(1)
					write(400, &code.Status{Code: 3, Message: "telemetry batch exceeds admission limits"})
					return
				}
			}
		}
	}
	rows, rejected := normalizeBatch(&payload, r.spool != nil)
	if r.spool != nil {
		if rejected != 0 {
			r.rejected.Add(uint64(rejected))
			write(400, &code.Status{Code: 3, Message: "telemetry batch contains invalid or conflicting spans"})
			return
		}
		if err := r.spool.admit(req.Context(), rows); err != nil {
			r.failures.Add(1)
			if errors.Is(err, errSpoolConflict) || errors.Is(err, errSpoolBatch) {
				write(400, &code.Status{Code: 3, Message: err.Error()})
				return
			}
			r.logger.Warn("durable telemetry admission failed", "reason", "spool unavailable or at capacity")
			write(503, &code.Status{Code: 14, Message: "telemetry spool unavailable or at capacity"})
			return
		}
		write(200, &collector.ExportTraceServiceResponse{})
		return
	}
	if len(rows) > 0 {
		if err := r.store.Insert(req.Context(), rows); err != nil {
			r.failures.Add(1)
			r.logger.Error("telemetry insert failed", "reason", "storage unavailable or rejected batch")
			write(503, &code.Status{Code: 14, Message: "telemetry storage unavailable"})
			return
		}
	}
	r.stored.Add(uint64(len(rows)))
	r.rejected.Add(uint64(rejected))
	response := &collector.ExportTraceServiceResponse{}
	if rejected > 0 {
		r.logger.Warn("invalid spans rejected", "count", rejected)
		response.PartialSuccess = &collector.ExportTracePartialSuccess{RejectedSpans: int64(rejected), ErrorMessage: "invalid span identity, relationship, timestamp, or duplicate identity"}
	}
	write(200, response)
}

type ClickHouse struct {
	URL, User, Password string
	Client              *http.Client
}

func (s ClickHouse) query(ctx context.Context, sql string, body io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, body)
	if err != nil {
		return err
	}
	query := req.URL.Query()
	query.Set("query", sql)
	// Wait for ClickHouse to finish before accepting the HTTP success status.
	query.Set("wait_end_of_query", "1")
	req.URL.RawQuery = query.Encode()
	req.SetBasicAuth(s.User, s.Password)
	resp, err := s.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-ClickHouse-Exception-Code") != "" {
		return fmt.Errorf("ClickHouse HTTP status %d", resp.StatusCode)
	}
	const maxReply = 8192
	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		return err
	}
	// INSERT has an empty success body. A payload here can be a late exception.
	if n > maxReply || body != nil && n != 0 {
		return errors.New("unexpected ClickHouse response body")
	}
	return ctx.Err()
}

func (s ClickHouse) Ping(ctx context.Context) error {
	return s.query(ctx, "SELECT 1 FROM causalatch.spans LIMIT 1", nil)
}
func (s ClickHouse) Insert(ctx context.Context, rows []Span) error {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	for _, row := range rows {
		if err := encoder.Encode(row); err != nil {
			return err
		}
	}
	return s.query(ctx, "INSERT INTO causalatch.spans FORMAT JSONEachRow", &body)
}
