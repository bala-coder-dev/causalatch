# CausaLatch

CausaLatch is a standalone incident debugger for multi-agent workflows. The showcase runs a synthetic helpdesk incident under two deadlines and follows a ticket update from request through the policy decision, dispatch, and authoritative ticket version. The local repository has its own Git history and data store.

## Run the incident demo

Install Go 1.25 or newer. From the project folder:

```sh
go test ./...
go run . -deadline normal
go run . -deadline tight
go run . -scenario exhausted
go run . -scenario tool-error
go run . -scenario commit-error
go run . -inspect <run-id>
```

Each simulation creates a run and emits the replay snapshot and ticket version as JSON. The runtime uses an embedded local database. It requires no external accounts or services.

Use the value of `replay.id` with `-inspect` to read a saved run without dispatching a second write. See [runtime architecture](ARCHITECTURE.md) for expected results and recovery limits.

## Architecture and build phases

| Phase | Components and stack | Exit check |
| --- | --- | --- |
| 1. Runtime and write evidence | Go, bbolt, seeded helpdesk fixture, monotonic deadline | Normal deadline dispatches one write and commits version 2. Tight or exact deadline yields zero dispatches and preserves version 1. |
| 2. Telemetry ingestion | OpenTelemetry Collector with OTLP HTTP/gRPC, Go normalization, ClickHouse trace analytics | Both protocols deliver test traces. Span and event identity are preserved and sensitive fixture content is absent from storage and responses. |
| 3. Deterministic projection | Go projection, bbolt for authoritative state/events, ClickHouse for span queries | Replay converges after duplicate or reordered arrival. Missing evidence is visible. An unsupported ordering claim is shown as unknown. |
| 4. Investigation workspace | React, TypeScript, Three.js, synchronized 2D timeline, Go HTTP and WebSocket APIs | Follow a live run, select the shared dependency, scrub the write decision, and reconnect to a fresh snapshot after a gap. |
| 5. Showcase release | Repeatable fixtures, demo walkthrough, benchmarks, public project metadata | Measure replay completeness, ingest-to-display lag, and scrub latency for 1,000- and 10,000-span cases. Compare diagnosis time and accuracy across 3D and 2D views. |

## Run the telemetry pipeline

Run from the repository root with Docker Engine and Compose v2 or newer.

```powershell
docker compose up -d --build --wait
Invoke-RestMethod http://127.0.0.1:13133/
Invoke-WebRequest http://127.0.0.1:8080/healthz

$env:OTEL_EXPORTER_OTLP_ENDPOINT = 'http://127.0.0.1:4318'
$run = go run . -telemetry http -deadline normal | ConvertFrom-Json

$env:OTEL_EXPORTER_OTLP_ENDPOINT = 'http://127.0.0.1:4317'
$denied = go run . -telemetry grpc -deadline tight | ConvertFrom-Json

$run.ticketVersion
$denied.ticketVersion
docker compose exec -T clickhouse clickhouse-client --query "SELECT trace_id, span_id, parent_span_id, operation_name, start_ns, duration_ns, span_attributes FROM causalatch.spans FINAL WHERE run_id = '$($run.replay.id)' ORDER BY start_ns"
Invoke-RestMethod http://127.0.0.1:8080/metrics
```

Collector health returns HTTP 200 and storage readiness returns HTTP 204. Ticket versions are 2 and 1. Poll the ClickHouse query for a few seconds while Collector batches arrive. The runtime CLI runs on the host and uses bbolt for its authoritative ticket and event database. If your terminal lacks Go on PATH, replace `go` with the full executable path.

Historical evidence has a zero duration and carries `causalatch.evidence_point` and `causalatch.sequence`. Unknown metadata labels are omitted or stored as empty strings. The stricter catalog applies to new ingestion.

The default Go suite runs unit tests and skips the live pipeline. Run the live tests explicitly against Compose using the commands below.

```powershell
go test ./...
$env:CAUSALATCH_INTEGRATION = '1'
go test -count=1 -v ./internal/telemetry -run TestComposePipeline
Remove-Item Env:CAUSALATCH_INTEGRATION
docker compose down
```

[Telemetry CI](.github/workflows/phase-2.yml) runs formatting, unit tests, vet and module verification separately from the live Compose tests. The integration job cleans up its disposable stack even after failure.

ClickHouse data survives `docker compose down`. See [the architecture](ARCHITECTURE.md) for privacy, identity and retry semantics.

## Related work

Agent observability and replay are established categories. See [AgentMesh](https://github.com/raghuece455/AgentMesh), [AgentTrace](https://github.com/jimmybentley/AgentTrace), and [TraceBloom](https://github.com/hugo-vicente11/TraceBloom). CausaLatch develops its own write evidence model and controlled comparison fixture.

