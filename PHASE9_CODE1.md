# Phase 9 CODE-1 · Runtime format consistency

The accepted implementation baseline is SEC-3 commit `5033c6f3066d959596cbc702d62ed6feb90b372e`. The audit found different interpretations of the same runtime bbolt file in investigation, reconciliation and checkpoint recovery. This change centralizes structural checks inside caller-owned transactions. It requires no migration or database service.

## Runtime format and compatibility

The runtime writer creates four buckets. `records` contains a bucket per run with JSON records keyed by record ID. Each payload repeats the run and record identities. `tickets` maps a run to a nonzero one-byte version when a version is present. `conflicts` holds opaque legacy markers for a run. `runs` remains a legacy bucket. The writer still creates it and live enumeration still uses `records`.

| Input | Live investigation | Reconciliation | Checkpoint |
| --- | --- | --- | --- |
| Missing `runs`, other required buckets present | Reads existing evidence | Rejects without writing | Rejects before publication |
| Missing `records`, `tickets`, or `conflicts` | Generic 503, no ETag or warehouse query | Rejects without writing | Rejects before publication |
| Healthy store, absent run | Existing 404 or telemetry-only behavior | UNKNOWN | No run to validate |
| Missing ticket or verification within a readable run | Preserves absence and normal proof rules | UNKNOWN unless the existing independent proof supports verification | Preserves incomplete evidence |
| Contradictory, structurally valid proof | UNKNOWN under the existing proof rules | UNKNOWN | Preserves the original evidence |
| Targeted malformed ticket, orphan metadata, scalar run or malformed record | Generic 503, no partial evidence, ETag, or warehouse query | Rejects without writing | Rejects malformed runtime evidence before publication |
| Evidence over the existing live limit | Existing 422 for detail | Existing cap and no verification append | Existing checkpoint record and byte limits |

List validation checks the shape of run entries touched by its cursor, without decoding their incidents. Non-run keys retain the previous skip behavior. Checkpoint requires canonical run IDs and validates every ticket and conflict entry independently. A conflict key must name an existing run bucket and its scalar value must be nonempty UTF-8 with no NUL byte. The warning bytes remain opaque and are preserved on restore. Targeted reads validate the selected warning without scanning unrelated runs. Internal historic CLI readers can read short run keys. CLI output requires a ticket and reads its version and records in one snapshot. Export remains best effort and emits no runtime evidence from a structurally failed read.

The independent review reproduction at `7a68609` used real bbolt runtime and bound spool fixtures. Orphan scalars, orphan nested buckets, empty markers, invalid UTF-8, and noncanonical conflict keys passed `checkpoint-files`, produced both staged database files, and emitted a metadata receipt. The old checkpoint walk visited `tickets` and `records`, leaving conflicts without matching runs invisible and malformed scalar warnings unchecked. The new conflict walk runs before any snapshot is written. The checkpoint Compose test challenges the publication workflow with a separate orphan fixture, compares source checksums, and verifies valid warning bytes and the original `UNKNOWN` outcome after a healthy restore.

Conflict warnings have a separate 4,096-byte limit, checked before scanning the contents. The historical writer introduced in `b09878b` emitted a fixed 71-byte warning, and `903dc0e` removed that write path. The cap preserves the historical bytes and the existing 8 MiB and 20,000-record limits. Oversized warnings are invalid storage in targeted reads and checkpoint validation.

The capture wrapper checks helper status before interpreting its receipt. A complete receipt from a running helper is provisional because the helper holds the bbolt locks until the warehouse snapshot finishes. The wrapper then closes the helper pipes and requires a successful exit before writing the manifest or seal. On a failed exit the helper's inherited stderr retains the original storage error, and the wrapper reports its exit status. A successful exit with an empty, incomplete, or malformed receipt is reported separately.

Validation borrows existing bbolt transactions. Runtime writer lifetimes, lifecycle lock order, file identity checks, the 300 ms live lock budget, reconciliation's write preflight and proof recheck, and checkpoint fences and bbolt page checks retain their existing owners. SEC-3 gates requests before evidence access. Fresh evidence is still required for conditional replies. Warehouse/spool identity and recovery have their own validation paths.

## Reproduction

```sh
go test -count=1 ./...
go test -race -count=1 ./...
go vet ./...
go mod verify
python3 deploy/qualify_code1.py --out /new/private/output/code1
python3 deploy/qualify_phase9.py --trials 3 --out /new/private/output/historical
```

The CODE-1 harness archives both Git revisions, copies identical fixtures into each, builds once, and alternates order over five pairs. Each small fixture uses 400 measured operations to resolve short-request tails. Other cases use 40. The harness records raw benchmark output, p50/p95/p99 for the HTTP handler cases, allocations, checkpoint scan and physical validation, and Linux process peak RSS for the process running the larger case group. It also runs the existing contention harness for five alternating pairs and gates each candidate workload on at least 99% availability and read p95 under 75 ms. The HTTP microbenchmarks run without ClickHouse to isolate runtime validation. The historical Compose suite covers actual ClickHouse, live polling and recovery.

See the candidate's Console CI artifacts for `phase9-code1`, `phase9-qualification`, and `phase9-checkpoint`. Every benchmark command output is saved, and results preserve the exact revisions and fixture digests. The measurements cover the declared fixtures. They do not establish a production service level or characterize full-store validation over arbitrary historical archives.
