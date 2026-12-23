# Phase 9 Milestone 2 · Mutation reconciliation

The accepted baseline is `5f072a71173f01870487323dd686992513f885aa`. Reconciliation operates on one existing synthetic helpdesk mutation in the authoritative runtime database. The telemetry normalizer, spool, and investigation routes retain their existing responsibilities.

## Runtime transitions and crash windows

| Stage | Authoritative evidence and recovery behavior |
| --- | --- |
| Requested | The run and initial ticket version already exist. A request record identifies the operation and ticket. |
| Authorized or denied | A policy record records the deadline decision. The runtime writes an allowed decision and dispatch in one transaction. Denial leaves no dispatch. |
| Executed | The runtime records execution in its own transaction. A process can die with dispatch and execution present while the original ticket version still stands. Reconciliation has no action to execute in this window. |
| Committed or rolled back | The ticket version and commit record share a durable transaction. Rollback leaves the prior ticket version and may have a separate rollback record. A commit can survive while its post-commit verification is absent. |
| Verified | A separate transaction checks the ticket value and records verification. Recovery can append this evidence when the original chain still proves the commit. |
| Incident terminal | The runtime writes its completed, denied, failed, or cancelled outcome separately. A process can die before this write. Reconciliation preserves the terminal and treats the incident and mutation outcomes independently. |

## Authoritative proof and transaction

Replay and reconciliation use the same mutation evaluator. It follows the requested mutation through policy, dispatch, execution and commit, checks identity and ordering, detects competing evidence, verifies the single seed-to-commit increment and compares the current ticket value from the separate `tickets` bucket. The original bbolt runtime is the authority for both observations. ClickHouse telemetry cannot make an insufficient chain valid.

The reserved verification key is `verified`. A valid record has the canonical ID and kind, the original commit as parent, matching ticket and operation, the committed version, a positive observation time, and a sequence after the commit. A malformed or conflicting record blocks recovery. A valid existing record returns `ALREADY_VERIFIED` when the complete proof still holds. A first repair writes one new record with source `reconciliation` and an actual observation timestamp. It never updates a ticket, dispatches a tool, replaces evidence, or writes a terminal.

A missing terminal can reflect a crash. A failed or cancelled incident can still contain an authoritative commit. Those cases are eligible only with a complete chain and matching ticket state. A denied terminal, multiple terminal records, impossible terminal order, or a completed incident missing verification stays `UNKNOWN`. Replay keeps the existing outcomes for proven denial before dispatch, execution failure and rollback, and exposes a verified mutation as `COMMITTED` with `verified: true`.

The command checks eligibility in a read-only preflight and revalidates from scratch under the bbolt writer lock. The new record becomes authoritative at the synced write commit. The mutation can still be inspected after a kill before that commit, and a kill after it makes a retry a no-op. The command looks up one run and obeys the existing per-source 20,000-record, 8 MiB and dependency budgets, including space for the appended verification. It performs no global database scan.

## Operator command

```powershell
go run . reconcile -db data/causalatch.db -run <run-id> -request write-request
```

Supply the original request record ID and use an account with write access to the existing runtime file. The CLI emits one JSON result with `runId`, `requestId`, `status`, and an optional `reason`. `VERIFIED` means a new commit succeeded, `ALREADY_VERIFIED` means the existing proof still holds, and `UNKNOWN` means the available proof did not permit repair. A database or lock error exits nonzero. The file opener never creates the database or its buckets. It rejects a missing, empty, nonregular, replaced or malformed file and validates the required runtime buckets and records locally. On Windows it refuses a file whose writable bbolt mapping would resize it before verification. Use the native deployment platform for that file.

Run the command as a local operator. There is no HTTP write endpoint or retry worker. A busy writer can delay acquisition or cause a lock error. Invocation has no ClickHouse dependency. During an outage the read API can expose the newly verified bbolt mutation with `telemetryEvidence: unavailable`, an incomplete investigation, and no ETag. On recovery the new evidence yields a new validator, and subsequent reads may revalidate it.

## Verification and performance

The proof matrix covers valid recovery, valid existing verification, missing or competing evidence, malformed and noncanonical verification, denied and inconsistent terminals, and ticket-version drift. Concurrent reconciliation tests compare the original evidence and ticket bytes after all attempts. The crash tests kill a subprocess after execution, after durable commit, and immediately before and after verification commits. The operator tests compare original file bytes after failed preflights. A Compose test stops the isolated ClickHouse instance, reconciles while it is down, and verifies recovery and conditional replay with its original volume.

```sh
go test -race -count=1 ./...
go test -run '^$' -bench '^BenchmarkReconciliation$' -benchmem -benchtime=250ms -count=5 .
go test -run '^$' -bench '^Benchmark(IncidentPolling|VerifiedMutationProjection|NormalizeBatch)$' -benchmem -benchtime=250ms -count=5 ./internal/replay ./internal/telemetry
```

### Local measurements

These are medians of five Windows/amd64 runs with Go 1.27.5 on a Core i5-12450H. The reconciliation benchmark holds the database open and measures the proof and transaction, including a real synced commit for each successful repair. It excludes operator process startup, file-lock acquisition and fixture setup.

| Reconciliation workload | Time/op | Bytes/op | Allocations/op |
| --- | ---: | ---: | ---: |
| First verification | 2.37 ms | 34,072 | 226 |
| Already verified | 166.95 µs | 32,654 | 172 |
| Unknown with denied terminal | 157.19 µs | 29,879 | 161 |
| Repair with 19,999 existing records | 104.62 ms | 44,443,250 | 44,601 |

The same verified-mutation fixture was compiled against the accepted baseline and the candidate. The polling and normalization benchmarks use the existing fixtures in both revisions.

| Existing workload | Baseline → candidate median time | Baseline → candidate allocations/op |
| --- | ---: | ---: |
| Verified mutation projection | 31.00 → 31.82 µs | 108 → 107 |
| Conditional polling, 1,000 spans | 596.27 → 585.20 µs | 30 → 30 |
| Conditional polling, 10,000 spans | 4.94 → 4.87 ms | 30 → 30 |
| OTLP normalization | 268.00 → 274.14 µs | 406 → 406 |

The timing ranges overlapped in these samples. The largest repair is deliberately bounded but holds the writer for materially longer than a typical incident. Run it during an appropriate operator window if other clients are sensitive to lock contention.

## Remaining limits

Reconciliation depends on the original runtime database and its authoritative ticket value. Missing commit evidence, advanced ticket versions and conflicting records require investigation. The command does not repair corrupt pages, infer missing stages, recover externally executed actions, assign historical timestamps to missing records, or scan for candidate mutations. An operator can perform one bounded repair at a time without adding a background workload.
