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

### Data flow

```text
Synthetic agents → shared lookup fixture → deadline policy → ticket store
     │                                         │                  │
     │ OTLP                                    └── runtime events ┘
     ▼                                                    │
Collector → Go normalizer → ClickHouse                bbolt
                                    └── Go projection ────┘
                                             │
                                     HTTP and WebSocket
                                             │
                                     3D graph and timeline
```

bbolt owns the ticket version and committed write evidence. The runtime writes them atomically. GenAI spans provide timing and token evidence, while runtime events identify waits, retry attempts, authorization decisions, and dispatch. The UI reads a revisioned snapshot. Confirmed effects come from evidence committed with the ticket update. The first phase uses a scripted local lookup with real delays. MCP transport and OTLP integration belong to phase 2.

## Related work

Agent observability and replay are established categories. See [AgentMesh](https://github.com/raghuece455/AgentMesh), [AgentTrace](https://github.com/jimmybentley/AgentTrace), and [TraceBloom](https://github.com/hugo-vicente11/TraceBloom). CausaLatch develops its own write evidence model and controlled comparison fixture.

