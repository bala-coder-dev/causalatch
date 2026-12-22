# Phase 7 performance optimization

Phase 7 starts from `38c7b07fc3e492cc9f428916a94e505b43ccbf35`. The investigation protocol, console, telemetry schema, and bbolt mutation semantics use the existing architecture. The 20,000-row evidence cap per source, four admitted requests, 32 MiB ClickHouse response cap, and five-second ClickHouse client limit still apply.

## What the baseline showed

- The ClickHouse plan kept the `run_lookup` Bloom filter, selected 3 of 8 parts and 6 of 20 granules, then used `ReplacingSorted` and a two-way ordered stream merge for `FINAL` and `ORDER BY`. The baseline ClickHouse query log showed 38 ms p50 and 104 ms p95 for 130 read queries across the two polling sizes. These server times exclude Go decoding. Removing `FINAL` would expose duplicate spans, and removing ordering would change the ordered evidence comparison. The filter, order and deduplication remain in the query. [ReplacingMergeTree query-time deduplication](https://clickhouse.com/docs/engines/table-engines/mergetree-family/replacingmergetree#query-time-de-duplication--final)
- The live CPU profile spent 15% of samples in the JSON object decoder, including its callees. The projected reader accounted for 1.11 GB of sampled allocations across the whole polling run. Repeated field names and delimiters dominated much of the response. The reader now consumes nine tab-separated fields, carrying link IDs as validated 48-byte pairs. The query still selects only the required projection. The parser validates widths, numbers, terminators and exceptions, and rejects the entire read if any row is incomplete. Unknown labels remain outside the output. [TabSeparated escaping](https://clickhouse.com/docs/reference/formats/TabSeparated/TabSeparated)
- The graph profile showed costs in temporary span and parent maps, repeated construction of formatted IDs, and map work during parent walks. The graph uses typed span references, resolves endpoints to node offsets, and walks parent offsets using a byte slice. JSON encoding is still a major cost for a cold projection. The canonical span selection, issue reporting, and wire order are covered by replay and integration tests.
- The Phase 6 handler discarded its cache entry whenever the serialized response exceeded 8 MiB. The warmed 20,000-row fixture returned a 9,012,364-byte body. Phase 7 can retain a validator and the bounded evidence snapshot for that run without retaining its graph or encoded body. Any `304` still requires fresh bbolt and ClickHouse results that exactly match the entry.

## Polling consistency

The handler has one atomic cache slot. Small entries can include the full projection and body. Large entries include bounded source evidence and the ETag only. A full request whose ETag does not match must build its response, and a named projection may still build the graph. Degraded reads cannot populate the cache and the handler checks cancellation before sending a cached response.

The live probes count one ClickHouse read per poll before and after. A row count or part count can stay equal across a replacement. A latest timestamp can stay equal after delayed delivery. Background merges can change parts while preserving the evidence. Joining an already-started query could give a later request a read that predates its arrival. The implementation keeps independent fresh reads and uses no TTL, count-based validator, or in-flight query sharing. The two stores still have independent snapshots.

## Synthetic graph and encoding benchmarks

Windows amd64, Intel Core i5-12450H, Go 1.27.5, `GOMAXPROCS=4`. Medians of six one-operation runs per version, in Phase 6, Phase 7, Phase 7, Phase 6 order. Each fixture has a chronological parent chain plus a root link every eighth span. Timings apply to this input shape. Allocation totals are decimal MB per operation, including transient buffers. The 50K and 100K projections run in-process only.

| Spans | Graph ms before → after | Graph allocation MB before → after | Projection and JSON ms before → after | Projection and JSON MB before → after | Identical response bytes |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 10,000 | 31.37 → 10.33 | 7.84 → 6.11 | 56.04 → 32.91 | 39.53 → 37.81 | 4,882,426 |
| 20,000 | 61.22 → 18.64 | 15.70 → 12.24 | 132.55 → 62.96 | 78.47 → 75.01 | 9,787,426 |
| 50,000 | 198.56 → 60.92 | 37.30 → 29.82 | 331.76 → 195.23 | 192.26 → 184.78 | 24,502,426 |
| 100,000 | 462.12 → 124.67 | 74.60 → 59.66 | 695.74 → 348.34 | 379.91 → 364.97 | 49,027,429 |

Using one measured operation per run keeps the large JSON sizes comparable with the Phase 6 baseline and limits differences from JSON buffer reuse. JSON output still accounts for most allocation above 20,000 spans.

## Live polling against identical rows

The baseline and final test binaries read the same persisted traces with the same bbolt records, through the real Go handler on a TCP socket and the isolated ClickHouse container. Each row of the table is 32 requests. At that sample count p99 is the maximum observation. Queries are per HTTP request. Allocation includes the in-process HTTP driver and server. Heap is the largest Go heap sample taken at 10 ms intervals.

| Spans / concurrency | p50 before → after | p95 before → after | p99 before → after | Requests/s before → after | Allocated MB/request before → after | Sampled heap MB before → after |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 10K / 1 | 60.95 → 57.78 ms | 85.49 → 70.38 ms | 97.22 → 76.67 ms | 15.60 → 17.42 | 5.69 → 5.69 | 35.79 → 34.73 |
| 10K / 4 | 109.57 → 82.65 ms | 131.50 → 132.80 ms | 132.05 → 137.95 ms | 34.47 → 41.09 | 5.71 → 5.70 | 36.53 → 38.45 |
| 20K / 1 | 228.35 → 89.89 ms | 267.97 → 104.85 ms | 289.84 → 124.46 ms | 4.35 → 11.09 | 71.99 → 12.44 | 74.17 → 29.36 |
| 20K / 4 | 424.57 → 114.55 ms | 854.11 → 149.73 ms | 855.03 → 150.77 ms | 7.34 → 31.89 | 81.80 → 12.45 | 247.06 → 39.74 |

ClickHouse payloads dropped from 2,409,984 to 1,159,984 bytes at 10K and 4,819,984 to 2,319,984 bytes at 20K. All rows used one ClickHouse query per poll and all conditional responses had zero body bytes. Both fixture ETags and their full response lengths matched on the two binaries. Allocation counts per request at four-way concurrency dropped from 20,611 to 10,456 at 10K and from 141,263 to 20,480 at 20K. The small 10K four-way tail and sampled heap increases appeared in this profiled run alongside higher throughput and essentially equal allocated bytes per request.

### Endpoint sweep

The Phase 6 HTTP harness measured 30 sequential requests per endpoint. Both binaries used the same Compose stack, and each seeded its own 10,000-row run. The graph endpoint was the slowest in both runs. The bbolt-only list had a 0.04 ms p50 change and shares no altered read path with the other endpoints. ClickHouse queries per request were zero on the list and one on every other endpoint. Body sizes matched across versions.

| Endpoint | Phase 6 p50 / p95 / p99 ms | Phase 7 p50 / p95 / p99 ms | Requests/s before → after |
| --- | ---: | ---: | ---: |
| Run list | 0.54 / 1.74 / 3.58 | 0.58 / 1.61 / 4.85 | 1,508.76 → 1,248.09 |
| Full detail | 73.99 / 104.26 / 123.31 | 41.90 / 73.47 / 100.29 | 13.29 → 22.13 |
| Conditional detail | 55.59 / 77.67 / 77.71 | 32.67 / 49.65 / 52.68 | 16.68 → 29.35 |
| Summary | 53.76 / 74.14 / 78.13 | 36.15 / 45.61 / 47.06 | 17.56 → 27.56 |
| Graph | 86.60 / 111.67 / 112.58 | 61.96 / 88.11 / 88.33 | 11.26 → 16.03 |
| Timeline | 72.96 / 105.08 / 105.56 | 42.20 / 74.46 / 75.64 | 13.33 → 21.40 |
| Evidence | 58.13 / 74.61 / 79.47 | 30.32 / 38.34 / 39.93 | 16.70 → 31.86 |
| Explanation | 59.38 / 73.84 / 78.24 | 35.08 / 43.31 / 44.24 | 16.74 → 28.94 |

### Concurrent ingestion and merge pressure

Each 10K polling probe ran alongside a separate 100K OTLP ingestion run. ClickHouse recorded 190 completed `MergeParts` events in the Phase 6 measurement window and 194 in Phase 7, with 3.04 and 3.15 million rows processed by merges. These totals include background jobs while both probes were active and during the remainder of ingestion. Each run added its own unrelated trace to the same volume. The results describe contention in this local setup.

| Concurrent polls | p50 before → after | p95 before → after | p99 before → after | Requests/s before → after |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 80.83 → 40.14 ms | 110.12 → 54.73 ms | 114.62 → 74.45 ms | 11.98 → 24.44 |
| 4 | 186.98 → 78.21 ms | 285.80 → 93.50 ms | 289.01 → 95.51 ms | 18.88 → 46.64 |

Both 100K loads persisted and were rejected by the investigation cap. Use two terminals with `CAUSALATCH_PERF=1` to reproduce the contention probe. Run `TestPhase7LivePolling/10000` and `TestPhase5LivePerformance/100000` against the same performance project at the same time. Compare both versions and flush `system.query_log` and `system.part_log` with `SYSTEM FLUSH LOGS` to inspect query durations and merge activity for the test interval.

## Remaining limits

Cold snapshots still materialize complete graph JSON. A large validator-only hit helps conditional detail, while unconditional and named requests for that incident still pay projection costs. Each poll uses one fresh read per source. Sustained global ClickHouse memory pressure can still cause degraded reads or temporary unavailability. The Collector can lose pending spans during extended outages, and only bbolt proves a durable mutation. The measurements cover this local stack and these fixtures.

## Reproduce

Run the commands below in PowerShell. For baseline binaries, copy `phase7_live_test.go` and `internal/replay/phase7_benchmark_test.go` into a separate checkout of Phase 6. The duplicate/replacement test targets the final implementation. Keep the same disposable Compose volume and run the polling test on the two binaries in sequence. Neither binary changes an existing benchmark fixture when its expected row count is already present.

```powershell
New-Item -ItemType Directory -Force data/phase7 | Out-Null
$env:GOMAXPROCS='4'
go test ./internal/replay -run '^$' -bench '^BenchmarkPhase7Projection$' -benchmem -count=3 -benchtime=1x '-cpuprofile=data/phase7/graph.cpu' '-memprofile=data/phase7/graph.mem' '-o=data/phase7/graph.test.exe'
go tool pprof -top -alloc_space data/phase7/graph.test.exe data/phase7/graph.mem
docker compose -p causalatch-perf -f compose.yaml -f compose.perf.yaml up -d --build --wait
$env:CAUSALATCH_PERF='1'
go test -count=1 -v . -run '^TestPhase7Live(Polling|ValidatorWithDuplicateAndReplacement)$' '-cpuprofile=data/phase7/live.cpu' '-memprofile=data/phase7/live.mem' '-o=data/phase7/live.test.exe'
$env:CAUSALATCH_PERF_RESTART='1'
go test -count=1 -v . -run '^TestPhase5(LivePerformance|DatabaseRestart)$'
docker compose -p causalatch-perf -f compose.yaml -f compose.perf.yaml down
```

Use `go test -race ./...` with a supported compiler on the host or the Linux Actions runner. The console job also builds the frontend and the real Compose stack and runs the pipeline, investigation and browser suites. The isolated performance job uses the 1,000-span smoke fixture plus a real same-count ClickHouse replacement and restart.
