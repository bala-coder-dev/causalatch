package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const testRunID = "1234567890abcdef1234567890abcdef"

func TestClickHouseRejectsIncompleteReadsAndAcknowledgements(t *testing.T) {
	valid := `{"trace_id":"` + testRunID + `","span_id":"0000000000000001"}`
	for _, tc := range []struct {
		name      string
		body      string
		exception bool
		insert    bool
	}{
		{"query failed after rows", valid + "\nCode: query failed", false, false},
		{"query raised exception header", valid, true, false},
		{"invalid stored parent", `{"trace_id":"` + testRunID + `","span_id":"0000000000000001","parent_span_id":"invalid"}`, false, false},
		{"insert failed in body", "Code: insert failed", false, true},
		{"insert exception header", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if tc.insert && request.URL.Query().Get("wait_end_of_query") != "1" {
					t.Error("insert did not require a final acknowledgement")
				}
				if tc.exception {
					w.Header().Set("X-ClickHouse-Exception-Code", "1")
				}
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			storage := ClickHouse{URL: server.URL, Client: server.Client()}
			if tc.insert {
				if err := storage.Insert(t.Context(), []Span{{}}); err == nil {
					t.Fatal("database error was acknowledged")
				}
				return
			}
			if rows, err := (Reader{storage}).ByRun(t.Context(), testRunID); err == nil || len(rows) != 0 {
				t.Fatalf("invalid projection was accepted: %v, %v", rows, err)
			}
		})
	}
}

func TestSlowClickHouseReadPropagatesCancellation(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("max_threads") != "2" || query.Get("max_final_threads") != "2" || query.Get("max_memory_usage") != "134217728" || query.Get("max_execution_time") != "5" || query.Get("cancel_http_readonly_queries_on_client_close") != "1" {
			t.Errorf("missing investigation query limits: %v", query)
		}
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-time.After(3 * time.Second):
			t.Error("ClickHouse HTTP request remained active after cancellation")
		}
	}))
	defer server.Close()
	reader := Reader{ClickHouse{URL: server.URL, Client: server.Client()}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := reader.ByRun(ctx, testRunID)
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("reader did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("reader did not return")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("ClickHouse request did not stop")
	}
}

func TestProjectedRowsDoNotInheritPriorFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"trace_id":"%s","span_id":"0000000000000001","operation_name":"chat","record_id":"triage","end_ns":9}
{"trace_id":"%s","span_id":"0000000000000002","operation_name":"chat invoke_agent"}`, testRunID, testRunID)
	}))
	defer server.Close()
	rows, err := (Reader{ClickHouse{URL: server.URL, Client: server.Client()}}).ByRun(t.Context(), testRunID)
	if err != nil || len(rows) != 2 || rows[0].Operation != "chat" || rows[1].Operation != "" || rows[1].RecordID != "" || rows[1].EndNS != 0 {
		t.Fatalf("incorrect row decoding or label policy: %+v, %v", rows, err)
	}
}
