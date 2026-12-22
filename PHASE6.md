# Phase 6 backend hardening

The starting point was Phase 5 commit `26645a372785d08ada7efff5d3284051bd616bb6`. The work covers the synthetic runtime, bbolt transaction and read paths, OTLP ingestion, ClickHouse projection, graph and mutation replay, and every investigation API endpoint. The existing console served as the authenticated browser regression target.

## Audit and fixes

| Priority | Finding and root cause | Change |
| --- | --- | --- |
| Data integrity | A conflicting record ID returned success after retaining the old record. The surrounding bbolt transaction could then advance the ticket version without recording the matching commit. | A conflicting write now fails the surrounding transaction. An identical write remains idempotent. Readers still honor conflict markers already saved by older versions. |
| Data integrity | Replay could consume rows returned alongside an error. A corrupt bbolt row whose ID disagreed with its key could be projected as authoritative evidence. | Failed reads contribute no rows. bbolt rejects miskeyed records. The ClickHouse reader rejects invalid stored parent IDs and streams that end in an exception. |
| Data integrity | Multiple seed versions could change the inferred no-commit outcome when records were reordered. A mismatched verification version did not explicitly mark verification missing. | Conflicting seeds prevent the no-commit inference. A mismatched verification leaves the durable commit visible and marks matching verification evidence incomplete. |
| Recovery | An HTTP `200` could precede a ClickHouse exception. The insert path ignored the response bytes. | The normalizer requests a completed insert acknowledgement and rejects exception headers and unexpected insert response bodies. [ClickHouse HTTP response semantics](https://clickhouse.com/docs/interfaces/http) |
| Runtime correctness | A cancel signal arriving while the writer was being acquired could still admit a run or persist an intermediate event. | Normal transitions recheck the caller context inside the transaction. Recorded rollback, post-commit verification, and terminal evidence remain writable after cancellation. CLI and API server handle termination signals. |
| API consistency | A listing loaded page items and totals from two independent bbolt opens. Polls rebuilt the graph, encoded JSON and hashed the response even when the evidence was unchanged. | A listing uses one read transaction. The detail handler compares freshly read evidence with a single cached snapshot and reuses the graph, serialized body and validator on an exact match. Named views can reuse that graph. Weak tags, tag lists and `*` follow HTTP conditional GET semantics. [RFC 9110](https://www.rfc-editor.org/rfc/rfc9110.html#section-13.1.2) |
| Runtime and API allocations | Graph assembly kept full edge values in a map and copied them into the sorted output. ClickHouse projection allocated a decoder destination, a decoded ID buffer, and a temporary vocabulary string per row. | Build edges in one sorted slice, collapse duplicate edges, and remove only structural parent cycles. Reuse the ClickHouse decoder destination and validate lowercase hexadecimal IDs and exact allowlisted labels without temporary buffers. |

## Integrity and resource boundaries

- bbolt remains the only authority for mutations. A saved commit proves the commit record, and a matching verification record proves its observed version. Telemetry can describe execution and dependencies. It contributes no commit proof. Missing evidence leaves the mutation `UNKNOWN` when no durable chain establishes another outcome. A telemetry outage preserves independently verified commits and marks the combined reconstruction incomplete.
- Each detail request observes one bbolt transaction and one independently resolved ClickHouse result. There is no shared transaction or cross-store timestamp. Missing parents and dependency gaps can be observed and repaired by later arrivals. An identical evidence snapshot produces identical replay bytes. A response marked complete still cannot prove that every upstream span was delivered.
- The handler caches at most one successful detail projection, and only when its full response is at most 8 MiB. Fresh reads occur before every cache match. There is no TTL or change-counter shortcut. Cache equality includes source availability, full source contents, and run ID. Browser responses retain `Cache-Control: no-store` and remain behind the same authorization checks.
- The public API admits four concurrent requests. The detail deadline is eight seconds, the list deadline is five seconds, and the default ClickHouse client timeout is five seconds. The bbolt read-only open has a lock timeout of at most 300 ms and honors an earlier request deadline subject to the driver's lock polling. Projected inputs are bounded at 20,000 rows per source, 8 MiB of bbolt JSON, 32 MiB of ClickHouse response data, and 80,000 explicit wait/link references. Parent edges are bounded by row count. Corrupt or over-limit evidence is never silently truncated. A resource limit returns `422`. A bbolt failure returns `503`, while a ClickHouse failure can return explicitly degraded replay when bbolt evidence is available.
- ClickHouse investigation reads request two query workers and two `FINAL` workers, a 128 MiB per-query memory budget, and a five-second server execution budget. The reader also requests cancellation on HTTP disconnect. Before these changes, query logs showed a 43.64 MiB maximum for successful projections and up to 24 participating threads. One read received error 241 while background merges were hitting the isolated server's 1.80 GiB internal ceiling. The query budgets limit reader contention. Background merges and other clients still share the server's global memory. Custom ClickHouse profiles must permit the settings sent by the reader. [ClickHouse query complexity settings](https://clickhouse.com/docs/concepts/features/configuration/settings/query-complexity)
- The limit is a resource boundary for synchronous reconstruction. A simple cursor would traverse a moving ClickHouse result and could separate a graph edge from its evidence. A future larger investigation would need an immutable evidence snapshot plus separately bounded graph and timeline pages. The Phase 6 implementation keeps the current limit.
- The Collector's queue remains in memory. A restart or sustained outage can lose pending telemetry. ClickHouse `FINAL` deduplicates immutable IDs. Cross-request conflicting payloads can still replace older telemetry and cannot be audited after background merges. This limitation does not affect authoritative bbolt evidence. The ClickHouse result limit caps outputs and does not cap the number of granules the server may scan. The bbolt CLI still holds an exclusive file lock while writing and an investigation can briefly see storage unavailability.

## Verification

Regression tests cover duplicate delivery, reverse and delayed span arrival, missing parents, graph cycles, conflicting seeds, cancellation, bad ClickHouse acknowledgement, and authoritative transaction rollback. A real subprocess is killed with a bbolt write in progress. Reopening preserves the earlier verified commit and discards both writes of the interrupted transaction. The isolated Compose test stops and restarts ClickHouse, checks that an earlier ETag does not mask the outage, and compares the recovered replay byte for byte. Backpressure tests hold all four slots, send 32 excess requests, cancel the admitted requests and verify slot recovery. The network cancellation test confirms that a slow HTTP evidence request stops after its client cancels.

## Synthetic measurements

Windows amd64, Intel Core i5-12450H and Go 1.27.5. The graph and projection table uses medians of three alternating baseline and Phase 6 runs at `GOMAXPROCS=4` with a 500 ms target. Allocations are decimal MB per operation and include transient JSON buffers. The 50,000-span case showed uneven JSON buffer reuse across runs. These fixtures exclude database and network latency.

| Workload | Baseline time | Phase 6 time | Baseline allocation | Phase 6 allocation |
| --- | ---: | ---: | ---: | ---: |
| 1,000 spans, graph | 2.06 ms | 1.71 ms | 0.93 MB | 0.71 MB |
| 10,000 spans, graph | 27.43 ms | 24.96 ms | 8.32 MB | 6.62 MB |
| 1,000 spans, projection and JSON | 3.94 ms | 4.00 ms | 2.04 MB | 1.63 MB |
| 10,000 spans, projection and JSON | 43.94 ms | 45.94 ms | 27.57 MB | 21.81 MB |
| 50,000 spans, projection and JSON | 276.53 ms | 274.29 ms | 91.94 MB | 126.11 MB |
| 100,000 spans, projection and JSON | 689.40 ms | 586.13 ms | 262.66 MB | 249.02 MB |

The synthetic conditional HTTP handler benchmark copies its span input on every request and omits database and transport latency. The 10,000-span median fell from 52.84 ms and 31.55 MB to 4.26 ms and 1.29 MB after enabling exact snapshot reuse. At 1,000 spans it fell from 5.58 ms and 2.77 MB to 0.48 ms and 0.14 MB. A later profiled run showed the same allocation totals with slower wall-clock timings. Snapshot query and decoding work remains on the live path.

The 128-span normalizer benchmark dropped from 402 to 314 µs per operation and from 165 to 99 kB allocated. A single 500 ms sample per version measured durable synthetic runtime execution at 26.39 and 20.88 ms, and the bbolt open-and-copy path at 0.98 and 1.02 ms. The latter two include local file I/O and the samples do not establish a runtime or bbolt speedup.

The Phase 5 allocation profile attributed 52% of sampled allocation space to graph assembly including its callees, and 47% to JSON marshalling. In the first Phase 6 live profile the ClickHouse reader accounted for 76%, including per-label buffers. After label, ID and row-buffer changes, the same live test command sampled 2.22 GB of allocations versus 4.32 GB before that change. The second profiled run also had one fewer completed 10,000-span probe series due to the ClickHouse memory error. These totals locate allocation sources and do not represent a matched per-request improvement. The first live mutex profile recorded 156 ms aggregate contention for the test, mainly in the Go runtime. The handler cache has no lock around storage reads, comparison, graph construction or response encoding.

## Live Compose and API measurements

The complete post-fix sweep passed against the accumulated Compose volume under background merge pressure. It observed 12 resource samples. ClickHouse peaked at 1.44 GB and 760% CPU across cores. The sampled Go test-process heap peaked at 33.9 MB. The API returned `422` for 50,000 and 100,000 rows. At both supported sizes the eight-request concurrency probe returned four `200` responses and four bounded `503` overload responses.

| Spans | Persisted in | Spans per second | Active storage delta |
| --- | ---: | ---: | ---: |
| 1,000 | 0.43 s | 2,323 | 18,311 B |
| 10,000 | 1.30 s | 7,690 | 210,630 B |
| 50,000 | 13.86 s | 3,607 | 1,058,478 B |
| 100,000 | 11.72 s | 8,535 | 2,113,840 B |

Storage deltas vary with background merges. These development measurements do not establish production capacity or sustained multi-tenant throughput.

| 10,000-row endpoint | Initial Phase 5 p50 | Phase 6 under pressure p50 / p95 / p99 | Phase 6 requests/s | Body bytes | ClickHouse requests per probe |
| --- | ---: | ---: | ---: | ---: | ---: |
| Run list | 1.67 ms | 1.66 / 2.27 / 21.13 ms | 457.78 | 58 | 0 |
| Full detail | 161.07 ms | 271.55 / 442.60 / 480.27 ms | 3.44 | 4,512,364 | 1 |
| Conditional detail, `304` | 154.85 ms | 243.94 / 292.89 / 308.11 ms | 4.07 | 0 | 1 |
| Summary | 129.29 ms | 239.01 / 295.05 / 304.48 ms | 4.14 | 278 | 1 |
| Graph | 160.71 ms | 307.82 / 371.16 / 433.65 ms | 3.19 | 4,508,565 | 1 |
| Timeline | 156.36 ms | 285.12 / 335.28 / 393.80 ms | 3.50 | 1,564,187 | 1 |
| Evidence | 142.24 ms | 244.76 / 285.86 / 296.46 ms | 3.99 | 2,259 | 1 |
| Explanation | 140.13 ms | 232.69 / 287.81 / 311.97 ms | 4.16 | 3,715 | 1 |

The baseline and pressured sample used the same probe code with different database states. Use the synthetic before-and-after comparison to isolate application work. The run list is the only endpoint that reduces database transactions, from two bbolt transactions to one. Conditional detail avoids rebuilding and re-encoding the snapshot while accepting the same evidence-read cost as a regular request.

A second comparison ran the same API test against one fresh Compose volume, in Phase 5 then Phase 6 order. For 10,000-row conditional polling, p50/p95/p99 fell from 260.20/293.56/324.21 ms to 112.01/147.79/190.15 ms, and throughput went from 3.80 to 8.80 sequential requests per second. At 1,000 rows, the same percentiles went from 45.43/63.44/104.84 ms to 25.93/40.98/48.14 ms. Full 10,000-row detail improved at p50 from 264.46 to 140.66 ms, while the p99 sample increased from 298.69 to 488.70 ms. Both runs used one ClickHouse query per request and identical response sizes. They ran sequentially and generated independent synthetic incidents, so this comparison includes normal host, storage, and cache variation.

## Reproduce

Run these commands from the repository root in PowerShell.

```powershell
New-Item -ItemType Directory -Force data/phase6 | Out-Null
go test ./internal/replay -run '^$' -bench '^Benchmark(Investigation|LargeInvestigation|IncidentPolling)$' -benchmem -count=3 -benchtime=500ms '-cpuprofile=data/phase6/replay.cpu' '-memprofile=data/phase6/replay.mem' '-o=data/phase6/replay.test.exe'
go tool pprof -top data/phase6/replay.test.exe data/phase6/replay.cpu
go tool pprof -top -alloc_space data/phase6/replay.test.exe data/phase6/replay.mem
go test . -run '^$' -bench '^BenchmarkIncidentRuntimeAndStore$' -benchmem -benchtime=500ms
go test ./internal/telemetry -run '^$' -bench '^BenchmarkNormalizeBatch$' -benchmem -benchtime=500ms
docker compose -p causalatch-perf -f compose.yaml -f compose.perf.yaml up -d --build --wait
$env:CAUSALATCH_PERF='1'
$env:CAUSALATCH_PERF_RESTART='1'
$env:CAUSALATCH_PERF_STATS='1'
go test -count=1 -v . -run '^TestPhase(5(LivePerformance|DatabaseRestart)|6LiveAPI)$' '-cpuprofile=data/phase6/live.cpu' '-memprofile=data/phase6/live.mem' '-mutexprofile=data/phase6/live.mutex' '-blockprofile=data/phase6/live.block' '-o=data/phase6/live.test.exe'
docker compose -p causalatch-perf -f compose.yaml -f compose.perf.yaml down
```

The live API probe measures 30 sequential requests per endpoint and size. At that sample count, p99 is the maximum observation. It uses the existing ClickHouse and bbolt adapters, with a real local HTTP listener and no browser. The full regression workflow separately builds and tests the authenticated console. The CI performance job runs with the Go race detector and the 1,000-span smoke fixture.

To reproduce the fresh-volume comparison, use a disposable volume for the isolated project and run `TestPhase6LiveAPI` twice against it. First build the test with `phase6_api_test.go` copied into a checkout of the Phase 5 baseline, then run it from Phase 6. Keep the same Collector, normalizer and ClickHouse containers for both runs.
