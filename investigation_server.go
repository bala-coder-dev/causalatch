package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"causalatch/internal/console"
	"causalatch/internal/operatorauth"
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
		user := os.Getenv("CLICKHOUSE_USER")
		password := os.Getenv("CLICKHOUSE_PASSWORD")
		secretPath := os.Getenv("CLICKHOUSE_PASSWORD_FILE")
		if webDir != "" && (user != "spool_reader" || secretPath == "") {
			return errors.New("authenticated investigation requires the spool_reader identity and password file")
		}
		client := &http.Client{Timeout: 5 * time.Second}
		if secretPath != "" {
			if user == "" || user == "default" || password != "" || u.RawQuery != "" || u.Fragment != "" {
				return errors.New("ClickHouse reader password file requires a dedicated user and an endpoint without query or fragment")
			}
			file, err := os.Open(secretPath)
			if err != nil {
				return errors.New("ClickHouse reader password file unavailable")
			}
			secret, err := io.ReadAll(io.LimitReader(file, 4097))
			closeErr := file.Close()
			password = strings.TrimRight(string(secret), "\r\n")
			if err != nil || closeErr != nil || len(secret) > 4096 || password == "" {
				return errors.New("invalid ClickHouse reader password file")
			}
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		}
		engine.Telemetry = telemetry.Reader{ClickHouse: telemetry.ClickHouse{
			URL: u.String(), User: user, Password: password, Client: client,
		}}
	}
	handler := engine.Handler()
	if webDir != "" {
		socketDir := os.Getenv("CAUSALATCH_AUTH_PUBLIC_DIR")
		uid, uidErr := strconv.ParseUint(os.Getenv("CAUSALATCH_AUTH_UID"), 10, 32)
		if socketDir == "" || uidErr != nil || uid == 0 {
			return errors.New("authenticated investigation requires an operator authentication authority")
		}
		client := operatorauth.Client{PublicDir: socketDir, AuthorityUID: uint32(uid)}
		handler, err = console.Handler(handler, os.DirFS(webDir), os.Getenv("CAUSALATCH_CONSOLE_ORIGIN"), os.Getenv("CAUSALATCH_CONSOLE_PROXY_IP"), client)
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
