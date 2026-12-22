package telemetry

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

type blockingStore struct{ entered chan struct{} }

func (s blockingStore) Insert(ctx context.Context, _ []Span) error {
	s.entered <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}
func (s blockingStore) Ping(context.Context) error { return nil }

func TestIngestionBackpressureAndCancellation(t *testing.T) {
	request, _ := pair(t)
	payload, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 5)
	handler := NewReceiver(blockingStore{entered}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	send := func(ctx context.Context) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(payload)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/x-protobuf")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response.Code
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 4)
	for range cap(done) {
		go func() { done <- send(ctx) }()
	}
	for range cap(done) {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("request did not acquire slot")
		}
	}
	overflow, cancelOverflow := context.WithTimeout(t.Context(), time.Second)
	defer cancelOverflow()
	if status := send(overflow); status != 503 {
		t.Fatal("expected ingestion backpressure", status)
	}
	select {
	case <-entered:
		t.Fatal("overload reached the store")
	default:
	}
	cancel()
	for range cap(done) {
		select {
		case status := <-done:
			if status != 503 {
				t.Fatal(status)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled ingestion request leaked")
		}
	}
	go func() { done <- send(ctx) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("ingestion slot stayed occupied")
	}
	if status := <-done; status != 503 {
		t.Fatal(status)
	}
}
