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

The seed and commit records retain version history. Cancellation records a terminal event when storage remains available. A process crash can leave an incomplete run. Inspect its saved records with the run ID. Treat missing evidence as unknown. Recovery supports inspection only and never automatically repeats a write. Older runs may lack lifecycle and verification events.

The CLI uses synthetic labels and local storage. Keep database files private and outside version control. No external model or remote tool participates in these fixtures.

## Telemetry ingestion

```text
Go SDK runtime -> Collector OTLP HTTP or gRPC -> OTLP HTTP -> Go normalizer -> ClickHouse
      |
      +-> bbolt authoritative incident state and runtime records
```

The runtime exports one root span per invocation when enabled. Measured SDK spans describe runtime work. Timestamped evidence spans describe persisted event points and retain the run ID and record ID. Only bbolt proves that a ticket commit or verification occurred. The normalizer accepts OTLP Protobuf and JSON at `POST /v1/traces`. Compose publishes Collector gRPC 4317, Collector HTTP 4318, Collector health 13133 and normalizer HTTP 8080 on loopback. Storage is accessible through the internal Docker network. The normalizer exposes `GET /healthz` and `GET /metrics`.

The [versioned schema](deploy/001-spans.sql) stores trace, span, parent and link IDs, nanosecond timestamps, computed duration, status, scope, attributes, events and run/record correlation. Trace IDs and span IDs are lowercase hex. The sorting key supports trace lookup. The run ID Bloom filter and time min/max index help skip unrelated data. ReplacingMergeTree groups duplicate identities in one partition and discards copies during merges. Query with `FINAL` for logical deduplication before background merges finish. A conflicting payload with the same IDs can replace the older payload. CausaLatch assumes producers treat completed span identities as immutable.

The receiver validates identities and timestamp ranges and uses OTLP partial success to count rejected spans. Storage failure returns a retryable response. Collector delivery uses bounded in-memory queues with backoff. Replay after an ambiguous insert can produce duplicate rows. A Collector restart can lose queued telemetry. Runtime evidence stays in bbolt.

Privacy controls combine an attribute allowlist and bounded identifier validation. Prompt/message bodies, ticket contents, exception messages, status text, trace state and unknown attributes are omitted. Identifier fields are for operational metadata only. Never put customer data into otherwise allowed names or IDs. Local Compose uses loopback and an isolated storage network without authentication or TLS. Use authenticated and encrypted ingress before exposing it on a shared network.

Pinned components are Collector Contrib 0.144.0, Go SDK 1.40.0, OTLP Go types 1.9.0 and ClickHouse 25.8.15.35. The normalizer uses ClickHouse's HTTP interface and the standard Go client. Runtime correlation keys use the `causalatch.*` namespace. Model/tool names and token counters use OpenTelemetry GenAI convention keys.

[OTLP](https://opentelemetry.io/docs/specs/otlp/), [Go exporters](https://opentelemetry.io/docs/languages/go/exporters/), [Collector configuration](https://opentelemetry.io/docs/collector/configuration/) and [ReplacingMergeTree](https://clickhouse.com/docs/engines/table-engines/mergetree-family/replacingmergetree).
