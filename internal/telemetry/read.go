package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"causalatch/internal/replay"
)

// Reader projects only investigation fields from ClickHouse, including when
// the volume contains telemetry ingested under an older privacy policy.
type Reader struct{ ClickHouse }

type spanRow struct {
	TraceID   string   `json:"trace_id"`
	SpanID    string   `json:"span_id"`
	ParentID  string   `json:"parent_span_id"`
	RecordID  string   `json:"record_id"`
	Operation string   `json:"operation_name"`
	Start     uint64   `json:"start_ns"`
	End       uint64   `json:"end_ns"`
	Status    int32    `json:"status_code"`
	Targets   []string `json:"targets"`
}

func (r Reader) ByRun(ctx context.Context, id string) ([]replay.Span, error) {
	return r.read(ctx, "run_id", id)
}
func (r Reader) ByTrace(ctx context.Context, id string) ([]replay.Span, error) {
	return r.read(ctx, "trace_id", id)
}

func (r Reader) read(ctx context.Context, column, id string) ([]replay.Span, error) {
	if !replay.ValidID(id, 16) {
		return nil, replay.ErrNotFound
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, nil)
	if err != nil {
		return nil, err
	}
	query := req.URL.Query()
	query.Set("query", "SELECT trace_id,span_id,parent_span_id,record_id,operation_name,start_ns,end_ns,status_code, "+
		"arrayMap(link -> concat(link.trace_id, ':', link.span_id), links) AS targets "+
		"FROM causalatch.spans FINAL WHERE "+column+" = {id:String} ORDER BY trace_id,span_id LIMIT "+
		strconv.Itoa(replay.MaxEvidence+1)+" FORMAT JSONEachRow")
	query.Set("param_id", id)
	query.Set("output_format_json_quote_64bit_integers", "0")
	// FINAL and a large store can use many workers even for a small result.
	// Leave headroom for concurrent investigations and background merges.
	query.Set("max_threads", "2")
	query.Set("max_final_threads", "2")
	query.Set("max_memory_usage", strconv.Itoa(128<<20))
	query.Set("max_execution_time", "5")
	query.Set("timeout_before_checking_execution_speed", "0")
	query.Set("cancel_http_readonly_queries_on_client_close", "1")
	req.URL.RawQuery = query.Encode()
	req.SetBasicAuth(r.User, r.Password)
	response, err := r.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("X-ClickHouse-Exception-Code") != "" {
		return nil, fmt.Errorf("ClickHouse query status %d", response.StatusCode)
	}
	const maxBytes = 32 << 20
	body := &io.LimitedReader{R: response.Body, N: maxBytes + 1}
	dec := json.NewDecoder(body)
	rows := make([]replay.Span, 0)
	var row spanRow
	for {
		row = spanRow{}
		err := dec.Decode(&row)
		if body.N == 0 {
			return nil, replay.ErrLimit
		}
		if errors.Is(err, io.EOF) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		if len(rows) >= replay.MaxEvidence {
			return nil, replay.ErrLimit
		}
		if !replay.ValidID(row.TraceID, 16) || !replay.ValidID(row.SpanID, 8) {
			return nil, errors.New("invalid stored span identity")
		}
		if row.ParentID != "" && !replay.ValidID(row.ParentID, 8) {
			return nil, errors.New("invalid stored parent identity")
		}
		span := replay.Span{
			Ref: replay.Ref{TraceID: row.TraceID, SpanID: row.SpanID}, ParentID: row.ParentID,
			RecordID:  permitted(row.RecordID, labelCatalog["causalatch.record_id"]),
			Operation: operationName(row.Operation), StartNS: row.Start, EndNS: row.End, Status: row.Status,
		}
		for _, target := range row.Targets {
			traceID, spanID, _ := strings.Cut(target, ":")
			if !replay.ValidID(traceID, 16) || !replay.ValidID(spanID, 8) {
				return nil, errors.New("invalid stored link identity")
			}
			span.Links = append(span.Links, replay.Ref{TraceID: traceID, SpanID: spanID})
		}
		rows = append(rows, span)
	}
}
