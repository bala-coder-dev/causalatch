# CausaLatch

CausaLatch is a standalone incident debugger for multi-agent workflows. The showcase runs a synthetic helpdesk incident under two deadlines and follows a ticket update from request through the policy decision, dispatch, and authoritative ticket version. The local repository has its own Git history and data store.

## Run the incident demo

Install Go 1.27.5 or newer. From the project folder:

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
| 4. Investigation workspace | React, TypeScript, interactive 2D SVG, an event timeline, and authenticated Go HTTP polling | Inspect shared dependencies, navigate from timeline to evidence, and see late telemetry on refresh. |
| 5. Performance and reliability | Go profiles, isolated Compose load tests, benchmarks, and race checks | Measure graph and API costs, test recovery and backpressure, and validate ingestion through 100,000 spans. |
| 6. Backend hardening | Atomic runtime evidence, bounded snapshot reuse, and HTTP evidence validation | Preserve mutation integrity during crashes and outages, and reduce repeated replay work. |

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

## Investigate a saved incident

Start Compose, generate a run with OTLP enabled, then start the investigation API in a separate terminal using the same local database.

```powershell
docker compose up -d --build --wait
$env:OTEL_EXPORTER_OTLP_ENDPOINT = 'http://127.0.0.1:4318'
$run = go run . -telemetry http -deadline normal | ConvertFrom-Json
$run.replay.id
```

```powershell
$env:CLICKHOUSE_URL = 'http://127.0.0.1:8123/'
$env:CLICKHOUSE_USER = 'default'
go run . -listen 127.0.0.1:8090
```

```powershell
Invoke-RestMethod http://127.0.0.1:8090/api/v1/incidents
$base = 'http://127.0.0.1:8090/api/v1/incidents'
Invoke-RestMethod "$base/<run-id>/explanation" | ConvertTo-Json -Depth 12
```

Replace `<run-id>` with the emitted ID. A completed write shows `COMMITTED` with `verified: true`. Generate a `-deadline tight` run for a denied write or use `-scenario commit-error` to compare a rollback. Without `CLICKHOUSE_URL` the API reports telemetry as disabled and can still inspect bbolt records.

| GET endpoint | Result |
| --- | --- |
| `/api/v1/incidents?limit=25&after=<run-id>` | Paginated bbolt run IDs in key order |
| `/api/v1/incidents/{runID}` | Investigation snapshot |
| `/api/v1/incidents/{runID}/graph` | Nodes, typed edges, and issues |
| `/api/v1/incidents/{runID}/timeline` | Chronological nodes and ordering issues |
| `/api/v1/incidents/{runID}/evidence` | Recorded mutation stages and current ticket version |
| `/api/v1/incidents/{runID}/explanation` | Outcome, provenance, retries, waits, decisions, and missing evidence |

A cursor resumes after the supplied ID. Refresh an incident to read late telemetry. Run both integration suites and the scale benchmarks from the repository root:

```powershell
$env:CAUSALATCH_INTEGRATION = '1'
go test -p 1 -count=1 -v ./... -run '^TestCompose(Pipeline|Investigation)$'
Remove-Item Env:CAUSALATCH_INTEGRATION
go test ./internal/replay -run '^$' -bench '^BenchmarkInvestigation$' -benchmem
```

`explanation.complete` describes the evidence available in this investigation snapshot. It requires one consistent authoritative bbolt terminal record, successful telemetry with spans or explicitly disabled telemetry, a resolved proof for every recorded mutation request, and agreement between the latest commit and current ticket version when a commit is recorded. Missing runtime parents or waits, missing span parents or in-scope link targets, parent cycles, and conflicting span identities, seed versions or mutation records make it false. Ordering and timestamp diagnostics and optional producer-reported correlations remain visible without changing completeness by themselves.

An OpenTelemetry link is in scope when its target trace has at least one span in the snapshot. A missing target in that trace emits `missing_span_link` and makes the investigation incomplete. A link to a trace outside the snapshot emits `missing_external_span_link` and is informational. If both endpoints are available, a cross-trace link is preserved as a `span_link` edge. Replay does not fetch other traces to follow optional links. Each mutation's `verified` flag still comes from its independent bbolt proof and may be true for an incomplete investigation.

See [Phase 3 architecture and limits](PHASE3.md) for data ownership and verification semantics.

## Investigation console

Start the authenticated console and its Docker dependencies from the repository root. Use a disposable checkout for the synthetic demonstrations if your regular bbolt store contains genuine incidents.

Provision a ClickHouse `spool_reader` user and mount its password as a Compose secret before starting the demo. Set `CAUSALATCH_CONSOLE_READER_USERS_FILE` to the ClickHouse user configuration and `CAUSALATCH_DURABLE_READER_FILE` to the matching secret file. The [least-privilege deployment notes](PHASE9_SEC2.md) show how to generate disposable fixtures on Linux and describe the required grant.

The authenticated console also requires the Linux operator authentication authority. Before starting Compose, follow the [operator provisioning and recovery guide](PHASE9_SEC3.md) to initialize its independent state and create an individual account. Use the demo Compose files below in place of the durable Compose files when initializing the demo. Allow the authority's five-minute startup hold to finish before signing in.

```powershell
$env:CAUSALATCH_DEMO_MANIFEST = Join-Path (Get-Location) 'data/console-demo.json'
$env:OTEL_EXPORTER_OTLP_TRACES_ENDPOINT = 'http://127.0.0.1:4318/v1/traces'
docker compose -f compose.yaml -f compose.console.yaml up -d --build --wait
go test -count=1 -v . -run '^TestSeedConsoleDemo$'
Get-Content -Raw $env:CAUSALATCH_DEMO_MANIFEST
```

Open [the console](http://127.0.0.1:8090) and sign in. The fixture manifest identifies the verified, denied, failed, incomplete, and delayed-telemetry runs. Open the verified run from the dashboard and select its commit node. Switch to Timeline, filter for `verified`, and follow the evidence button to the recorded mutation stages. Explanation links back to its supporting events. The fixture includes a retry. The incomplete fixture has a recorded execution with a missing commit and remains unknown.

To demonstrate live arrival, open the `late` run and publish its saved telemetry after the console shows telemetry missing:

```powershell
go test -count=1 -v . -run '^TestPublishConsoleLateTelemetry$'
```

The next visible-page poll updates telemetry and relationships without modifying the incident. The browser tests reproduce this flow. Seed fresh runs before repeating a test that expects late telemetry.

```powershell
npm --prefix console ci
npm --prefix console test
npm --prefix console run build
Push-Location console
npx playwright install chromium
npm run test:e2e
Pop-Location
```

The frontend tests require Node 22.22.2 or newer in the Node 22 line, Node 24.15+ in the Node 24 line, or Node 26+. The browser tests read the synthetic manifest and console password from the process environment. On Linux set `CAUSALATCH_CONSOLE_UID` and `CAUSALATCH_CONSOLE_GID` to the owner of the local bbolt file before starting Compose. Use the exact public HTTPS origin in `CAUSALATCH_CONSOLE_ORIGIN` behind a TLS reverse proxy that preserves Host. Read [console security and deployment limits](PHASE4.md) before sharing a deployment.

## Performance and reliability

The [Phase 5 report](PHASE5.md) includes baseline profiles, replay measurements, live ingestion and API results, and reproducible commands. The isolated load stack uses separate loopback ports and a separate ClickHouse volume. Investigations return `422` above the 20,000-row source cap.

The [Phase 6 report](PHASE6.md) documents the transaction and read fixes, conditional polling, per-endpoint measurements, and the limits of the two-store consistency model.

## Related work

Agent observability and replay are established categories. See [AgentMesh](https://github.com/raghuece455/AgentMesh), [AgentTrace](https://github.com/jimmybentley/AgentTrace), and [TraceBloom](https://github.com/hugo-vicente11/TraceBloom). CausaLatch develops its own write evidence model and controlled comparison fixture.

