# CausaLatch runtime

Each simulation owns an isolated synthetic ticket. A single bbolt transaction reserves the run ID, seeds version 1 and records its origin. Concurrent callers using the same ID receive at most one successful admission. The scripted lookup times out once and allows one retry. The normal schedule takes 1,120 ms plus local overhead.

| Scenario | Dispatch | Tool result | Durable version | Terminal event |
| --- | --- | --- | --- | --- |
| normal | 1 | processed | 2 | completed |
| tight or exactly at deadline | 0 | skipped | 1 | denied |
| exhausted | 0 | lookup failed twice | 1 | failed |
| tool-error | 1 | rejected | 1 | failed |
| commit-error | 1 | processed, then transaction rolled back | 1 | failed |

The deadline governs admission to the local tool. The runtime checks the monotonic clock under the bbolt writer lock. It saves the policy result and any dispatch together. Execution is a separate synthetic processing step. A third transaction checks the current version, updates it and appends the commit event. The rollback fixture aborts that transaction after both writes. A subsequent read verifies the stored version. The synthetic state consists of the version alone.

The seed and commit records retain version history. The runtime checks cancellation after acquiring the writer for each normal transition. When storage remains available, it records cancellation, an observed rollback, or verification of an already-committed write even after the caller disconnects. Conflicting record content aborts the transaction that tried to write it. Identical records are idempotent and legacy conflict markers still reduce replay confidence. A process crash can leave an incomplete run. Recovery supports inspection only, with no automatic repetition of a write. Older runs may lack lifecycle and verification events.

The CLI uses synthetic labels and local storage. Keep database files private and outside version control. No external model or remote tool participates in these fixtures.

## Telemetry ingestion

```text
Go SDK runtime -> Collector OTLP HTTP or gRPC -> OTLP HTTP -> Go normalizer -> ClickHouse
      |
      +-> bbolt authoritative incident state and runtime records
```

The runtime root starts at the invocation boundary rounded down to bbolt's millisecond precision. It ends when the simulation returns, before snapshot serialization or export. The root's incident event uses the original bbolt timestamp. Other runtime records use the original timestamp as both span endpoints and event time. They carry the `causalatch.evidence_point` flag and sequence. These zero-duration points represent evidence, while measured operation spans carry durations. Parent edges between points represent causal ancestry. The exporter emits parent spans first and orders records by timestamp, sequence and record ID. Only bbolt proves a ticket commit or verification. The normalizer accepts OTLP Protobuf and JSON at `POST /v1/traces`. Compose publishes Collector gRPC 4317, Collector HTTP 4318, Collector health 13133 and normalizer HTTP 8080 on loopback. Storage is accessible through a dedicated Docker bridge and loopback HTTP port 8123 for the investigation reader. The normalizer exposes `GET /healthz` and `GET /metrics`.

The exporter starts all evidence spans with their original parent relationships, then adds `WaitFor` links using the target spans' actual contexts. This preserves shared dependencies, forward references, and both sides of a multi-record dependency cycle. Links never change span parentage. Repeated target IDs collapse to the first occurrence. Missing targets, invalid contexts, and self-links are omitted. The runtime SDK has no per-span link count cap for the finite incident graph. [OpenTelemetry span links](https://opentelemetry.io/docs/specs/otel/trace/api/#add-link)

The [versioned schema](deploy/001-spans.sql) stores trace, span, parent and link IDs, nanosecond timestamps, computed duration, status, scope, attributes, events and run/record correlation. Trace IDs and span IDs are lowercase hex. The sorting key supports trace lookup. The run ID Bloom filter and time min/max index help skip unrelated data. ReplacingMergeTree groups duplicate identities in one partition and discards copies during merges. Query with `FINAL` for logical deduplication before background merges finish. A conflicting payload with the same IDs can replace the older payload. CausaLatch assumes producers treat completed span identities as immutable.

### Validation and retries

Span and trace IDs must be nonzero and the required length. Parent IDs must be empty or valid, and a span cannot parent itself. Missing parents may arrive later. The normalizer rejects parent cycles present within a request. A span must start after the Unix epoch and end at or after its start within the signed nanosecond range. Events must fall within the inclusive span bounds. Malformed links or self-links reject the entire span and contribute one rejection to OTLP partial success.

The first structurally valid identity in a request reserves the trace and span ID pair. Later copies are counted as rejected. Cycle validation then runs on the selected rows. Across requests, ClickHouse queries use `FINAL`. Storage errors are retryable. The Collector acknowledges ingress before the normalizer writes to disk. Bounded in-memory buffering and retry limits mean a restart or sustained outage can lose pending telemetry.

### Privacy

An exact catalog controls which values survive in each string metadata field. Unlisted service, model, tool and runtime labels are omitted. Unlisted span, event and scope labels become empty. Prompt and message bodies, ticket contents, exception messages, status text, trace state and unknown attributes are omitted. Responses and logs contain fixed reasons and counts.

Opaque trace, span and run IDs have structural checks. Numeric counters and allowed labels still come from producers. A producer could encode data in permitted fields, so use trusted instrumentation. The policy applies to new ingestion. Existing volumes can contain telemetry accepted under the earlier policy. Local Compose binds ingress and ClickHouse HTTP to loopback, with a dedicated bridge between storage and the normalizer. Shared deployments require authentication and TLS.

Pinned components are Collector Contrib 0.144.0, Go SDK 1.47.0, OTLP Go types 1.11.0 and ClickHouse 25.8.15.35. The normalizer uses ClickHouse's HTTP interface and the standard Go client. It requests a final insert acknowledgement and rejects ClickHouse error headers and unexpected insert response bodies. Runtime correlation keys use the `causalatch.*` namespace. Model/tool names and token counters use OpenTelemetry GenAI convention keys.

[OTLP](https://opentelemetry.io/docs/specs/otlp/), [Go exporters](https://opentelemetry.io/docs/languages/go/exporters/), [Collector configuration](https://opentelemetry.io/docs/collector/configuration/) and [ReplacingMergeTree](https://clickhouse.com/docs/engines/table-engines/mergetree-family/replacingmergetree).

## Investigation console

The React build and authenticated Go API share one origin. The shell adds session authorization around the Phase 3 API and serves static assets. Browser refreshes use read-only requests, with ETag validation for incident snapshots. The console container opens the bbolt path read-only and reads ClickHouse through the storage bridge. The dashboard summarizes bounded pages, while the URL retains an investigation's run, view, and evidence selection. See [Phase 4](PHASE4.md) for authentication, replay behavior, and performance limits.

## Performance engineering

Graph assembly indexes compact offsets into contiguous node storage and sorts offsets before assembling the timeline. It collects relationships in a single edge slice, sorts it and collapses duplicate edges. A parent walk uses shared visit state to detect structural cycles. Wait and link cycles remain visible. [Phase 5](PHASE5.md) documents the initial optimization and the isolated load stack.

Each investigation request re-reads bbolt and ClickHouse as independent snapshots. The HTTP handler can reuse one prior projection and its encoded full response when those inputs are equal. Late telemetry, read failures, and new runtime records are observed before serving cached data. The run listing reads the page and total count in one bbolt transaction. The four-request admission limit and 20,000 rows per source remain in force. [Phase 6](PHASE6.md) documents the integrity rules, resource limits and measurements.
