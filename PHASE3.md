# Phase 3 architecture and delivery

Phase 2 provides bbolt incident records, a CLI snapshot projection, and a write-only OTLP ingestion flow into ClickHouse. The bbolt record bucket is keyed by run and record ID. It contains decision, dispatch, execution, commit, and verification evidence. The ticket bucket holds current version. ClickHouse stores spans and links with run and record correlation keys. Its replacing table supports logical deduplication using FINAL. Neither input alone establishes a complete incident.

1. Define bounded read contracts for the two stores. Keep their existing write paths and CLI behavior.
2. Add read-only bbolt and ClickHouse adapters. Select safe telemetry columns and read at most 20,000 records or spans per query.
3. Build a deterministic graph using separate runtime evidence, execution parent, runtime wait, span link and correlation edges. Identify unresolved references, parent cycles and ordering inconsistencies.
4. Reconstruct each requested write using linked runtime records and report the evidence behind each outcome. A telemetry-only projection has an unknown mutation outcome.
5. Expose bounded, read-only incident endpoints and structured explanations.
6. Run real Compose tests, measure 1,000 and 10,000 spans, and verify branch CI.

bbolt is authoritative for state. A ClickHouse query and a bbolt read are separate snapshots, so a refresh can add late telemetry. Replay performs no writes and uses no tool clients.

## Implemented contracts

The API reads bbolt using a short-lived read-only database handle. A write in progress can hold the exclusive bbolt lock and cause a temporary `503`. The API never opens the store for writing. Its list endpoint enumerates bbolt incidents. A known run ID can inspect telemetry-only data even if the run has no bbolt records. ClickHouse uses a parameterized run or trace ID and selects fixed safe columns. The reader reapplies the operation and record label catalog to legacy rows.

The graph keeps runtime parent edges, runtime waits, OTLP parents, OTLP links, producer-reported correlation, and verified mutation evidence edges separate. Shared waits and cyclic dependency links remain visible. Runtime and telemetry parent cycles found within the snapshot are flagged and removed from structural edges. Missing references are reported. Edge and node IDs derive from their source record or span identity. Nanosecond times use decimal strings to preserve precision in JavaScript. Timeline order uses time, source, sequence and ID. Causal edges remain independent of that order. Timestamp inversions produce issues rather than new causal claims.

The verifier follows each request's operation, resource and parent chain. A commit requires an authoritative mutation record with a resulting version. An independent verification record with the same version establishes historical verification. The current version is checked against the newest commit and differences are reported separately. A denied decision, failed execution and explicit rollback have distinct outcomes. A failed terminal outcome with recorded successful execution, no recorded commit and an unchanged seeded version supports executed without commit. Missing or contradictory evidence yields unknown when the corresponding outcome cannot be established. An incident terminal event establishes its reported lifecycle outcome, while mutation evidence separately determines what happened to the ticket.

## Operating boundaries

The API binds to loopback and limits concurrent requests to four. Each query is bounded by a timeout and a 20,000-row cap per source. A limit error returns `422`, a missing incident `404`, and unavailable evidence `503`. With authoritative runtime data present, a telemetry outage yields a marked partial result. The development Compose stack publishes ClickHouse HTTP on loopback for the reader. The default local database account is unauthenticated. Shared deployments need authenticated read-only ClickHouse credentials and an authenticated API boundary.

The two databases have no shared snapshot or transaction. Collector buffering and delivery can leave telemetry incomplete. ClickHouse FINAL resolves duplicate stored spans, and the graph code canonically selects from conflicting span payloads still visible in the supplied snapshot. Links to spans outside the selected run appear as unresolved references. An inspection request is a fresh historical projection and never performs external operations.

## Local scale measurements

Measured on Windows amd64, Intel Core i5-12450H with Go 1.27.5. The benchmark uses synthetic parent and link edges over the stated number of spans. Graph time excludes database I/O. API projection includes graph reconstruction and JSON encoding. Allocation is cumulative bytes allocated per operation, and response size is the uncompressed JSON body before its trailing newline.

| Spans | Graph time | Graph allocated bytes | Projection and JSON time | Projection allocated bytes | Response bytes |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1,000 | 5.32 ms | 2,212,530 | 11.16 ms | 3,791,662 | 324,218 |
| 10,000 | 44.83 ms | 23,410,322 | 56.46 ms | 43,717,004 | 3,262,721 |
