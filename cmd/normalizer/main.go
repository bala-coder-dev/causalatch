package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"causalatch/internal/telemetry"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("normalizer exited", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	url := os.Getenv("CLICKHOUSE_URL")
	if url == "" {
		return errors.New("CLICKHOUSE_URL is required")
	}
	address := os.Getenv("NORMALIZER_ADDR")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	storage := telemetry.ClickHouse{URL: url, User: os.Getenv("CLICKHOUSE_USER"), Password: os.Getenv("CLICKHOUSE_PASSWORD"), Client: &http.Client{Timeout: 5 * time.Second}}
	server := &http.Server{
		Addr: address, Handler: telemetry.NewReceiver(storage, logger),
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	exited := make(chan error, 1)
	go func() { exited <- server.ListenAndServe() }()
	logger.Info("normalizer listening", "address", address)
	select {
	case err := <-exited:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}
