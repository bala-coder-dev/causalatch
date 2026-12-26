package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/storefence"
	bolt "go.etcd.io/bbolt"
)

func TestRuntimeReadersContinueDuringSimulationAndCheckpointDrains(t *testing.T) {
	const existing = "938123b983c82e9ba30582bf1500a91e"
	const active = "938123b983c82e9ba30582bf1500a91f"
	path := filepath.Join(t.TempDir(), "runtime.db")
	seedPhase8Runtime(t, path, existing)
	api := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}}.Handler())
	defer api.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	update, lease, err := beginRuntime(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	paused, resume := make(chan struct{}), make(chan struct{})
	clock := instantClock()
	wait := clock.wait
	first := true
	clock.wait = func(ctx context.Context, d time.Duration) error {
		if first {
			first = false
			close(paused)
			select {
			case <-resume:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return wait(ctx, d)
	}
	done := make(chan error, 1)
	go func() { done <- simulateWithUpdates(ctx, update, active, time.Minute, clock, "success") }()
	select {
	case <-paused:
	case <-ctx.Done():
		t.Fatal("simulation did not reach its idle interval")
	}
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			result, err := fetchPhase8(ctx, api.Client(), api.URL+"/api/v1/incidents/"+existing, "")
			if err != nil || result.status != http.StatusOK || result.tag == "" {
				t.Errorf("existing incident while simulation is idle: %+v, %v", result, err)
			}
		})
	}
	readers.Wait()
	endpoint := api.URL + "/api/v1/incidents/" + active
	before := getPhase8(t, api.Client(), endpoint, "", http.StatusOK)
	if view := before.investigation(t); view.Explanation.Complete || view.TicketVersion == nil || *view.TicketVersion != 1 {
		t.Fatal("in-flight run appeared complete or committed", view.Explanation)
	}
	if err := os.WriteFile(path+storefence.Suffix, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, blocked, err := beginRuntime(ctx, path); err == nil {
		blocked.Close()
		t.Fatal("fence admitted a new simulation")
	}
	if checkpoint, err := lockRuntime(ctx, path, 30*time.Millisecond); !errors.Is(err, bolt.ErrTimeout) {
		if checkpoint != nil {
			checkpoint.Close()
		}
		t.Fatalf("checkpoint did not wait for the admitted simulation: %v", err)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := lockRuntime(ctx, path, runtimeWriteBudget)
	if err != nil {
		t.Fatal(err)
	}
	defer checkpoint.Close()
	after := getPhase8(t, api.Client(), endpoint, before.tag, http.StatusOK)
	assertPhase8Mutation(t, after.investigation(t), "COMMITTED")
	if after.tag == before.tag || !after.investigation(t).Explanation.Complete {
		t.Fatal("fresh evidence did not replace the in-flight response")
	}
}

func TestReconciliationWaitsForRuntimeOwnership(t *testing.T) {
	db, path := reconciliationFixture(t, false, "")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, lease, err := beginRuntime(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	result, err := reconcileExisting(ctx, path, reconcileRun, reconcileRequest)
	if !errors.Is(err, context.DeadlineExceeded) || result.Status != reconciliationUnknown {
		t.Fatalf("reconciliation crossed the active runtime boundary: %+v, %v", result, err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	result, err = reconcileExisting(t.Context(), path, reconcileRun, reconcileRequest)
	if err != nil || result.Status != reconciliationVerified {
		t.Fatalf("reconciliation did not recover: %+v, %v", result, err)
	}
}

func TestRuntimeLockCancellationTimeoutAndReadRecovery(t *testing.T) {
	const run = "938123b983c82e9ba30582bf1500a91e"
	path := filepath.Join(t.TempDir(), "runtime.db")
	seedPhase8Runtime(t, path, run)
	api := httptest.NewServer(replay.Engine{Runtime: incidentReader{path}}.Handler())
	defer api.Close()
	endpoint := api.URL + "/api/v1/incidents/" + run
	before := getPhase8(t, api.Client(), endpoint, "", http.StatusOK)
	update, lease, err := beginRuntime(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	writer, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, err := (incidentReader{path}).Incident(ctx, run); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled read returned %v", err)
	}
	writeCtx, stopWrite := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer stopWrite()
	called := false
	if err := update(writeCtx, func(*bolt.Tx) error { called = true; return nil }); !errors.Is(err, context.DeadlineExceeded) || called {
		t.Fatalf("cancelled write reached transaction: %v, %v", called, err)
	}
	failed := getPhase8(t, api.Client(), endpoint, before.tag, http.StatusServiceUnavailable)
	if failed.tag != "" || string(failed.body) != "{\"error\":\"evidence unavailable\"}\n" {
		t.Fatal("lock contention returned a validator or partial stale response", failed)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if recovered := getPhase8(t, api.Client(), endpoint, before.tag, http.StatusNotModified); recovered.tag != before.tag || len(recovered.body) != 0 {
		t.Fatal("recovered read failed to revalidate", recovered)
	}
}
