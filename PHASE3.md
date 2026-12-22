# Phase 3 architecture and delivery

Phase 2 provides bbolt incident records, a CLI snapshot projection, and a write-only OTLP ingestion flow into ClickHouse. The bbolt record bucket is keyed by run and record ID. It contains decision, dispatch, execution, commit, and verification evidence. The ticket bucket holds current version. ClickHouse stores spans and links with run and record correlation keys. Its replacing table supports logical deduplication using FINAL. Neither input alone establishes a complete incident.

1. Define bounded read contracts for the two stores. Keep their existing write paths and CLI behavior.
2. Add read-only bbolt and ClickHouse adapters. Select safe telemetry columns and read at most 20,000 records or spans per query.
3. Build a deterministic graph using separate runtime evidence, execution parent, runtime wait, span link and correlation edges. Identify unresolved references, parent cycles and ordering inconsistencies.
4. Reconstruct each requested write using linked runtime records and report the evidence behind each outcome. A telemetry-only projection has an unknown mutation outcome.
5. Expose bounded, read-only incident endpoints and structured explanations.
6. Run real Compose tests, measure 1,000 and 10,000 spans, and verify branch CI.

bbolt is authoritative for state. A ClickHouse query and a bbolt read are separate snapshots, so a refresh can add late telemetry. Replay performs no writes and uses no tool clients.
