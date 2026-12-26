package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func execute() (result error) {
	if len(os.Args) > 1 && os.Args[1] == "operator-auth" {
		return runOperatorAuth(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "checkpoint-files" {
		return checkpointFiles(os.Args[2:], os.Stdin, os.Stdout)
	}
	if len(os.Args) > 1 && os.Args[1] == "reconcile" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runReconciliationCommand(ctx, os.Args[2:], os.Stdout, os.Stderr)
	}
	mode := flag.String("deadline", "normal", "demo deadline: normal or tight")
	path := flag.String("db", filepath.Join("data", "causalatch.db"), "local evidence database")
	scenario := flag.String("scenario", "success", "success, exhausted, tool-error or commit-error")
	inspect := flag.String("inspect", "", "read an existing run by ID")
	protocol := flag.String("telemetry", "", "export OTLP via http or grpc")
	listen := flag.String("listen", "", "serve the investigation API at a loopback address")
	webDir := flag.String("console-dir", "", "serve an authenticated frontend build")
	flag.Parse()
	if *listen != "" {
		return serveInvestigation(*listen, *path, *webDir)
	}
	var deadline time.Duration
	switch *mode {
	case "normal":
		deadline = 5 * time.Second
	case "tight":
		deadline = 800 * time.Millisecond
	default:
		return fmt.Errorf("unknown deadline mode %q", *mode)
	}
	id := *inspect
	if id == "" {
		var err error
		id, err = newRunID()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := os.MkdirAll(filepath.Dir(*path), 0700); err != nil {
			return err
		}
		update, lease, err := beginRuntime(ctx, *path)
		if err != nil {
			return err
		}
		defer lease.Close()
		var runtimeEnd time.Time
		if *protocol != "" {
			provider, err := runtimeTracer(ctx, *protocol)
			if err != nil {
				return err
			}
			defer func() {
				shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				result = errors.Join(result, provider.Shutdown(shutdown))
			}()
			tracer := provider.Tracer("causalatch/runtime")
			var root trace.Span
			ctx, root = startIncidentSpan(ctx, tracer, id, time.Now())
			defer func() {
				db, err := openRuntimeBolt(context.WithoutCancel(ctx), *path, runtimeReadBudget, bolt.Options{ReadOnly: true})
				if err == nil {
					if evidence, _, err := readSnapshot(context.WithoutCancel(ctx), db, id, false); err == nil {
						traceEvidence(ctx, tracer, evidence)
					}
					_ = db.Close()
				}
				if result != nil {
					root.SetStatus(codes.Error, "")
				}
				root.End(trace.WithTimestamp(runtimeEnd))
			}()
		}
		err = simulateWithUpdates(ctx, update, id, deadline, realClock, *scenario)
		runtimeEnd = time.Now()
		if err != nil {
			return fmt.Errorf("run %s: %w", id, err)
		}
	}
	db, err := openRuntimeBolt(context.Background(), *path, runtimeReadBudget, bolt.Options{ReadOnly: true})
	if err != nil {
		return err
	}
	defer db.Close()
	replay, version, err := readSnapshot(context.Background(), db, id, true)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(struct {
		TicketVersion int      `json:"ticketVersion"`
		Replay        Snapshot `json:"replay"`
	}{version, replay})
}

func main() {
	if err := execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
