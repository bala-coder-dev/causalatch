CREATE DATABASE IF NOT EXISTS causalatch;

CREATE TABLE IF NOT EXISTS causalatch.spans
(
    trace_id FixedString(32),
    span_id FixedString(16),
    parent_span_id String,
    run_id String,
    record_id String,
    service_name LowCardinality(String),
    operation_name LowCardinality(String),
    span_kind Int32,
    status_code Int32,
    start_ns UInt64,
    end_ns UInt64,
    start_time DateTime64(9, 'UTC') MATERIALIZED fromUnixTimestamp64Nano(toInt64(start_ns)),
    duration_ns UInt64 MATERIALIZED end_ns - start_ns,
    scope_name LowCardinality(String),
    scope_version LowCardinality(String),
    resource_attributes JSON,
    span_attributes JSON,
    events Array(Tuple(name String, time_ns UInt64, attributes JSON)),
    links Array(Tuple(trace_id String, span_id String)),
    INDEX run_lookup run_id TYPE bloom_filter GRANULARITY 1,
    INDEX start_lookup start_time TYPE minmax GRANULARITY 1
)
ENGINE = ReplacingMergeTree
PARTITION BY cityHash64(trace_id) % 16
ORDER BY (trace_id, span_id)
SETTINGS index_granularity = 2048;
