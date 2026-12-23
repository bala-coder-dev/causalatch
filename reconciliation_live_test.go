package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"causalatch/internal/replay"
	"causalatch/internal/telemetry"
)

func TestReconciliationLiveClickHouseOutage(t *testing.T) {
	if os.Getenv("CAUSALATCH_PERF") != "1" || os.Getenv("CAUSALATCH_PERF_RESTART") != "1" {
		t.Skip("requires isolated restart-enabled performance Compose")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	const warehouse = "causalatch-perf-clickhouse-1"
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if docker("inspect", "--format", "{{index .Config.Labels \"com.docker.compose.project\"}}/{{index .Config.Labels \"com.docker.compose.service\"}}", warehouse) != "causalatch-perf/clickhouse" {
		t.Fatal("wrong Compose database")
	}
	run, err := newRunID()
	if err != nil {
		t.Fatal(err)
	}
	db, path := reconciliationFixtureForRun(t, run, false, "")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	traceID, err := hex.DecodeString(run)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	perfIngest(t, ctx, client, traceID, 32)
	storage := telemetry.ClickHouse{URL: perfClickHouse, User: "default", Client: client}
	runtime := incidentReader{path}
	engine := replay.Engine{Runtime: runtime, Telemetry: telemetry.Reader{ClickHouse: storage}}
	server := httptest.NewServer(engine.Handler())
	defer server.Close()
	endpoint := server.URL + "/api/v1/incidents/" + run
	warm := getPhase8(t, server.Client(), endpoint, "", http.StatusOK)
	if warm.tag == "" {
		t.Fatal("healthy pre-reconciliation view has no validator")
	}
	assertPhase8Mutation(t, warm.investigation(t), "UNKNOWN")
	docker("stop", "--time", "0", warehouse)
	stopped := true
	defer func() {
		if stopped {
			recoverCtx, closeCtx := context.WithTimeout(context.Background(), 20*time.Second)
			defer closeCtx()
			if err := exec.CommandContext(recoverCtx, "docker", "start", warehouse).Run(); err != nil {
				t.Errorf("restore performance warehouse: %v", err)
			}
		}
	}()
	var output bytes.Buffer
	err = runReconciliationCommand(ctx, []string{"-db", path, "-run", run, "-request", reconcileRequest}, &output, io.Discard)
	var result reconciliationResult
	if err != nil || json.Unmarshal(output.Bytes(), &result) != nil || result.Status != reconciliationVerified {
		t.Fatalf("offline reconciliation: %s %v", &output, err)
	}
	for _, validator := range []string{warm.tag, "*"} {
		degraded := getPhase8(t, server.Client(), endpoint, validator, http.StatusOK)
		view := degraded.investigation(t)
		assertPhase8Mutation(t, view, "COMMITTED")
		if degraded.tag != "" || view.Explanation.Complete || view.Explanation.TelemetryEvidence != "unavailable" {
			t.Fatal("reconciliation weakened the Phase 8 degraded response")
		}
	}
	docker("start", warehouse)
	stopped = false
	for storage.Ping(ctx) != nil {
		select {
		case <-ctx.Done():
			t.Fatal("ClickHouse did not recover", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	server.Close()
	restarted := httptest.NewServer(engine.Handler())
	defer restarted.Close()
	endpoint = restarted.URL + "/api/v1/incidents/" + run
	after := getPhase8(t, restarted.Client(), endpoint, warm.tag, http.StatusOK)
	assertPhase8Mutation(t, after.investigation(t), "COMMITTED")
	if after.tag == "" || after.tag == warm.tag {
		t.Fatal("fresh verification did not change the investigation validator")
	}
	getPhase8(t, restarted.Client(), endpoint, after.tag, http.StatusNotModified)
	again, err := reconcileExisting(ctx, path, run, reconcileRequest)
	if err != nil || again.Status != reconciliationAlreadyVerified {
		t.Fatal(again, err)
	}
	evidence, err := runtime.Incident(ctx, run)
	if err != nil || evidence.TicketVersion == nil || *evidence.TicketVersion != 2 {
		t.Fatal("ticket version changed", err)
	}
	var dispatch, execution int
	for _, row := range evidence.Records {
		switch row.Kind {
		case "operation.dispatched":
			dispatch++
		case "operation.executed":
			execution++
		}
	}
	if dispatch != 1 || execution != 1 {
		t.Fatal("reconciliation changed dispatch or execution count", dispatch, execution)
	}
	t.Log("offline reconciliation verified version 2; one dispatch and execution; degraded reads carry no ETag; restarted replay revalidates")
}
