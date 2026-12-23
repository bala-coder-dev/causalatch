package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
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
	endpoint := os.Getenv("CLICKHOUSE_URL")
	if endpoint == "" {
		return errors.New("CLICKHOUSE_URL is required")
	}
	address := os.Getenv("NORMALIZER_ADDR")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	storage := telemetry.ClickHouse{URL: endpoint, User: os.Getenv("CLICKHOUSE_USER"), Password: os.Getenv("CLICKHOUSE_PASSWORD"), Client: &http.Client{Timeout: 5 * time.Second}}
	handler := telemetry.NewReceiver(storage, logger)
	if path := os.Getenv("CAUSALATCH_TELEMETRY_SPOOL"); path != "" {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(endpoint, "\r\n") {
			return errors.New("invalid durable ClickHouse endpoint")
		}
		if storage.User == "" || storage.User == "default" || storage.Password != "" {
			return errors.New("durable telemetry requires a dedicated user and a password file")
		}
		file, err := os.Open(os.Getenv("CLICKHOUSE_PASSWORD_FILE"))
		if err != nil {
			return errors.New("durable ClickHouse password file unavailable")
		}
		secret, err := io.ReadAll(io.LimitReader(file, 4097))
		_ = file.Close()
		if err != nil || len(secret) > 4096 {
			return errors.New("invalid durable ClickHouse password file")
		}
		storage.Password = strings.TrimRight(string(secret), "\r\n")
		if storage.Password == "" {
			return errors.New("empty durable ClickHouse password")
		}
		storage.Client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		spool, err := telemetry.OpenSpool(path)
		if err != nil {
			return err
		}
		defer spool.Close()
		if err := spool.WaitForDelivery(ctx, storage, logger); err != nil {
			return err
		}
		worker, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); spool.Deliver(worker, storage, logger) }()
		defer func() { cancel(); <-done }()
		handler = telemetry.NewDurableReceiver(spool, logger)
	}
	server := &http.Server{
		Addr: address, Handler: handler,
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second,
	}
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
