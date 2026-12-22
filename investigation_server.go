package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"causalatch/internal/console"
	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
)

func serveInvestigation(addr, path, webDir string) error {
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	if err != nil || (webDir == "" && (ip == nil || !ip.IsLoopback())) {
		return errors.New("investigation API requires a loopback address")
	}
	engine := replay.Engine{Runtime: incidentReader{path}}
	if value := os.Getenv("CLICKHOUSE_URL"); value != "" {
		u, err := url.Parse(value)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
			return errors.New("CLICKHOUSE_URL must be an HTTP endpoint without embedded credentials")
		}
		engine.Telemetry = telemetry.Reader{ClickHouse: telemetry.ClickHouse{
			URL: u.String(), User: os.Getenv("CLICKHOUSE_USER"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
			Client: &http.Client{Timeout: 5 * time.Second},
		}}
	}
	handler := engine.Handler()
	if webDir != "" {
		handler, err = console.Handler(handler, os.DirFS(webDir), os.Getenv("CAUSALATCH_CONSOLE_ORIGIN"), os.Getenv("CAUSALATCH_CONSOLE_PASSWORD"))
		if err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}
