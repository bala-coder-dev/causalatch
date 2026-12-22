# Phase 8 cross-store consistency and fault tolerance

The baseline is Phase 7 at `d49db43282610d5301836ed600dd90d3502f02a0`. The first Phase 8 commit added Phase 7 and Phase 8 as pull-request targets and enabled push CI for Phase 8. Both jobs passed on the branch-filter commit. [CI filter verification](https://github.com/bala-coder-dev/causalatch/actions/runs/51170263042)

## Observations and guarantees

| Observation | Investigation behavior |
| --- | --- |
| bbolt commit and verification are present, but no telemetry has arrived | The mutation can be `COMMITTED` and verified. Telemetry is `missing`, and reconstruction is incomplete. |
| Telemetry arrives before bbolt records | Telemetry and graph claims can be shown. The incident outcome is `UNKNOWN`; there is no authoritative mutation claim. |
| bbolt is inaccessible or returns corrupt data | `503`, even when telemetry could be read. A clean run lookup miss is handled separately. |
| ClickHouse fails while the bbolt snapshot is available | `200` with `telemetryEvidence: unavailable` and `complete: false`. The entire failed telemetry result is discarded. Independently verified bbolt mutations remain verified. The response carries no ETag and cannot return `304`. |
| ClickHouse fails and no bbolt run was found | `503`. The API cannot establish whether the incident exists in telemetry. |
| Both sources return usable evidence | Projection is deterministic. A matching validator can return `304` after the current request reads both sources. The ETag represents the serialized investigation. "Complete" means the available evidence satisfies replay's checks. It does not establish that every span was delivered. |
| A row, dependency, or response budget is exceeded | `422`; no truncated projection or validator is published. |

bbolt reads records, conflict flags, and current ticket version in one read transaction. ClickHouse reads one independently deduplicated query result. Those observations can describe different points in time. In the interleaving test, one request reads bbolt before a run exists and reads ClickHouse after its span is replaced. A later request can observe the verified bbolt mutation. The earlier request never borrows the later request's authority. A subsequent poll compares new reads against any available cache entry.

Independent reads do not establish a global timestamp, monotonic observation across overlapping requests, or a guarantee that either database remained unchanged between the read and the HTTP response. A change to source evidence that does not change the projected response can keep the same ETag. An `If-None-Match: *` on healthy evidence checks existence under HTTP semantics. A failed read never revalidates either form of request.

## Mutation proof

Phase 7 could expose `COMMITTED` without a matching verification record and could still mark a mutation verified while the stored ticket version disagreed. Phase 8 requires a consistent bbolt authorization, dispatch, execution, and durable commit chain. The commit must advance the single seed version by one. A distinct verification record must agree with the commit, and the current ticket version read alongside the evidence must agree as well. A failed request, competing write records, and contradictory terminal records prevent verification. A missing terminal record alone can follow a crash after a verified write. The existing terminal status describes the run independently of its mutation outcome.

The write and the commit record still share one bbolt transaction. Verification runs in its own post-commit transaction, where the state check and verification record insertion share the writer lock. If verification fails after the durable transaction, the persisted state can already have advanced while the API returns `UNKNOWN`. A rollback keeps the seeded version. Reopening an admitted run does not re-execute its mutation. A killed subprocess with an active write transaction leaves the earlier committed version and evidence intact.

## Complete ClickHouse reads

A TSV response can end after a well-formed line and still be incomplete. The reader requests completed output and requires `X-ClickHouse-Summary.result_rows` from the same query. A missing summary, mismatched decoded count, bad HTTP framing, malformed record, exception, or canceled request prevents all rows from entering replay or the cache. The verified count also sizes the bounded slice before decoding. This adds no database round trip. `FINAL`, ordering, and the compact Phase 7 wire fields remain in use. [ClickHouse HTTP summary and buffering](https://clickhouse.com/docs/interfaces/http)

The reader still enforces 20,000 rows per source, a 32 MiB HTTP body limit, and the 80,000 explicit dependency budget. Server-side buffering allows 4 MiB in memory before using temporary storage and requests a 64 MiB ClickHouse internal result limit. The existing query execution, memory, and worker caps still apply. Server-side limits are checked at execution stages. The client timeout remains an independent bound. A deployment that strips completion headers or disallows the query settings will receive unavailable reads. [ClickHouse query complexity limits](https://clickhouse.com/docs/concepts/features/configuration/settings/query-complexity)

## Reproducible verification

- Go tests inject a complete-row suffix loss, a transport close before the declared length, a bbolt file lock, verification-write conflict, and concurrent retries. An internal test checks the cache entry itself after a partial read.
- The mutation matrix covers version drift, missing ticket state, duplicate requests, orphaned and duplicate write records, contradictory terminals, and absent verification. Its seeded shuffles compare serialized bytes and ETags across repeated evidence permutations, including graph and issue order.
- The isolated Compose tests cover both arrival orders, real duplicate delivery, same-count replacement, reads spanning concurrent bbolt and ClickHouse writes, and same- and different-incident polling. The restart test observes the injected read in `system.processes` before stopping ClickHouse, checks the degraded response, and checks byte-identical recovery. Existing Phase 5–7 scale, crash, rollback, cancellation and partial-read regressions remain active.

Run these commands from the repository in PowerShell with the performance project on its dedicated ports.

```powershell
go test -count=1 ./...
docker compose -p causalatch-perf -f compose.yaml -f compose.perf.yaml up -d --build --wait
$env:CAUSALATCH_PERF='1'
$env:CAUSALATCH_PERF_RESTART='1'
$env:GOMAXPROCS='4'
go test -count=1 -v . -run '^TestPhase(5(LivePerformance|DatabaseRestart)|7Live(Polling|ValidatorWithDuplicateAndReplacement)|8Live(CrossStoreViews|RestartDuringRead))$'
docker compose -p causalatch-perf -f compose.yaml -f compose.perf.yaml down
```

Run `go test -race -count=1 ./...` on the Linux CI runner or on a supported local platform with a C compiler. The performance job also runs the live tests under the race detector. The console job runs the full Compose pipeline and authenticated browser tests.

## Performance regression check

The Phase 7 and Phase 8 binaries ran the unchanged `TestPhase7LivePolling` harness against the same persisted traces and deterministic bbolt fixtures on Windows amd64 with Go 1.27.5 and `GOMAXPROCS=4`. Run order was Phase 7, Phase 8, Phase 8, Phase 7. Each sample used 32 requests. The table uses the midpoint of the two per-version measurements and includes local HTTP driver allocations. ETags, full response bytes, ClickHouse wire bytes, and the one-query-per-poll workload matched. Knowing the completed row count avoids growing the decoded span slice repeatedly.

| Rows / concurrent requests | p50 ms Phase 7 → Phase 8 | p95 ms Phase 7 → Phase 8 | Requests/s Phase 7 → Phase 8 | Allocated MB/request Phase 7 → Phase 8 |
| --- | ---: | ---: | ---: | ---: |
| 10K / 1 | 27.24 → 25.46 | 37.65 → 35.80 | 35.84 → 38.15 | 5.69 → 1.66 |
| 10K / 4 | 53.47 → 52.70 | 67.40 → 58.96 | 70.29 → 72.22 | 5.70 → 1.68 |
| 20K / 1 | 44.78 → 40.09 | 57.92 → 50.92 | 21.53 → 24.06 | 12.44 → 3.27 |
| 20K / 4 | 103.86 → 93.81 | 136.99 → 113.61 | 35.23 → 40.42 | 12.46 → 3.28 |

The live regression sweep persisted all four fixtures from 1,000 through 100,000 spans. Both 50,000- and 100,000-span investigations returned `422`. The database restart, duplicate/replacement, and cross-store interleaving checks passed against that stack. Latency figures describe the local sample; the larger server-side spool can affect workloads outside this test.

## Remaining limits

The API cannot turn two independent databases into a distributed transaction. ClickHouse retention and merge rules can hide historical telemetry replacements. The Collector has in-memory queues and may lose data during extended outages. bbolt's exclusive file lock can temporarily make runtime reads unavailable. These conditions do not permit telemetry to establish a mutation or a failed read to extend cache freshness.
