package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"causalatch/internal/replay"
)

// Reader projects only investigation fields from ClickHouse, including when
// the volume contains telemetry ingested under an older privacy policy.
type Reader struct{ ClickHouse }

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
		"arrayStringConcat(arrayMap(link -> if(length(link.trace_id)=32 AND length(link.span_id)=16,"+
		"concat(link.trace_id,link.span_id),'!'),links)) AS targets "+
		"FROM causalatch.spans FINAL WHERE "+column+" = {id:String} ORDER BY trace_id,span_id LIMIT "+
		strconv.Itoa(replay.MaxEvidence+1)+" FORMAT TabSeparated")
	query.Set("param_id", id)
	// A clean EOF at a row boundary does not prove that the server sent every
	// row. Require the finished query's row count on this same response.
	query.Set("wait_end_of_query", "1")
	query.Set("buffer_size", strconv.Itoa(4<<20))
	query.Set("send_progress_in_http_headers", "0")
	query.Set("read_overflow_mode", "throw")
	query.Set("result_overflow_mode", "throw")
	query.Set("timeout_overflow_mode", "throw")
	// Bound server-side buffering as well as the encoded HTTP response. The
	// server counts internal result bytes rather than bytes of this TSV stream.
	query.Set("max_result_bytes", strconv.Itoa(64<<20))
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
	exception := response.Header.Get("X-ClickHouse-Exception-Code")
	if exception == "396" { // TOO_MANY_ROWS_OR_BYTES
		return nil, replay.ErrLimit
	}
	if response.StatusCode != http.StatusOK || exception != "" {
		return nil, fmt.Errorf("ClickHouse query status %d", response.StatusCode)
	}
	var summary struct {
		Rows *uint64 `json:"result_rows,string"`
	}
	if err := json.Unmarshal([]byte(response.Header.Get("X-ClickHouse-Summary")), &summary); err != nil || summary.Rows == nil {
		return nil, errors.New("missing completed ClickHouse result count")
	}
	if *summary.Rows > replay.MaxEvidence {
		return nil, replay.ErrLimit
	}
	expected := int(*summary.Rows)
	const maxBytes = 32 << 20
	body := &io.LimitedReader{R: response.Body, N: maxBytes + 1}
	dec := bufio.NewScanner(body)
	dec.Buffer(nil, maxBytes+1)
	dec.Split(terminatedRow)
	rows := make([]replay.Span, 0, expected)
	remainingLinks := replay.MaxDependencies
	var previousTrace string
	for dec.Scan() {
		if body.N == 0 || len(rows) >= replay.MaxEvidence {
			return nil, replay.ErrLimit
		}
		if len(rows) >= expected {
			return nil, errors.New("ClickHouse result contains more rows than declared")
		}
		if len(rows)%256 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		span, err := decodeProjectedRow(dec.Bytes(), previousTrace, remainingLinks)
		if err != nil {
			return nil, err
		}
		remainingLinks -= len(span.Links)
		previousTrace = span.TraceID
		rows = append(rows, span)
	}
	if body.N == 0 || errors.Is(dec.Err(), bufio.ErrTooLong) {
		return nil, replay.ErrLimit
	}
	if err := dec.Err(); err != nil {
		return nil, err
	}
	if response.Trailer.Get("X-ClickHouse-Exception-Code") != "" {
		return nil, errors.New("ClickHouse stream ended with an exception")
	}
	if len(rows) != expected {
		return nil, errors.New("ClickHouse result contains fewer rows than declared")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

// ClickHouse emits LF after each row and escapes in-field tab, LF and backslash.
func terminatedRow(data []byte, atEOF bool) (int, []byte, error) {
	if end := bytes.IndexByte(data, '\n'); end >= 0 {
		return end + 1, data[:end], nil
	}
	if atEOF && len(data) != 0 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return 0, nil, nil
}

func decodeProjectedRow(line []byte, previousTrace string, remainingLinks int) (replay.Span, error) {
	var fields [8][]byte
	for i := range fields {
		end := bytes.IndexByte(line, '\t')
		if end < 0 {
			return replay.Span{}, errors.New("incomplete ClickHouse projection row")
		}
		fields[i], line = line[:end], line[end+1:]
	}
	if bytes.IndexByte(line, '\t') >= 0 || !replay.ValidID(string(fields[0]), 16) || !replay.ValidID(string(fields[1]), 8) ||
		(len(fields[2]) != 0 && !replay.ValidID(string(fields[2]), 8)) {
		return replay.Span{}, errors.New("invalid stored span identity or row shape")
	}
	start, startErr := strconv.ParseUint(string(fields[5]), 10, 64)
	end, endErr := strconv.ParseUint(string(fields[6]), 10, 64)
	status, statusErr := strconv.ParseInt(string(fields[7]), 10, 32)
	if startErr != nil || endErr != nil || statusErr != nil {
		return replay.Span{}, errors.New("invalid stored span number")
	}
	// Escaped strings cannot match the label allowlists, whose tokens contain
	// no escapable characters. Raw evidence labels never reach the response.
	traceID := previousTrace
	if traceID != string(fields[0]) {
		traceID = string(fields[0])
	}
	ids := string(fields[1]) + string(fields[2])
	span := replay.Span{
		Ref: replay.Ref{TraceID: traceID, SpanID: ids[:16]}, ParentID: ids[16:],
		RecordID: permitted(string(fields[3]), labelCatalog["causalatch.record_id"]), Operation: operationName(string(fields[4])),
		StartNS: start, EndNS: end, Status: int32(status),
	}
	const linkWidth = 32 + 16
	if len(line)%linkWidth != 0 {
		return replay.Span{}, errors.New("invalid stored link width")
	}
	if len(line)/linkWidth > remainingLinks {
		return replay.Span{}, replay.ErrLimit
	}
	if len(line) != 0 {
		span.Links = make([]replay.Ref, 0, len(line)/linkWidth)
		targets := string(line)
		for len(targets) != 0 {
			traceID, spanID := targets[:32], targets[32:linkWidth]
			if !replay.ValidID(traceID, 16) || !replay.ValidID(spanID, 8) {
				return replay.Span{}, errors.New("invalid stored link identity")
			}
			span.Links = append(span.Links, replay.Ref{TraceID: traceID, SpanID: spanID})
			targets = targets[linkWidth:]
		}
	}
	return span, nil
}
