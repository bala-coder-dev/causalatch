# Phase 9 PERF-1 · Runtime investigation availability

Comparison baseline `5b9b8d696b2c3c3f6984d7452840ddfef6744883`.

## Ownership and consistency

The baseline simulation held an exclusive bbolt handle across tool waits, separate commits, response assembly and telemetry exporter shutdown. A different process could not open a read-only handle during that interval. Aligning or extending the API lock timeout would leave this contention in place and occupy more request slots. A single long-lived database owner could share bbolt snapshots within its process, but would require routing the CLI, repair and checkpoint commands through a new service boundary. This change keeps the existing local commands and shortens the bbolt writer handle to one transaction.

- Simulation owns a local advisory lock at `<runtime-file>.runtime-writer` through its final telemetry flush. It opens the writable database for one existing transaction at a time. A continuation opens the original file identity and will not create a missing database. It retries lock acquisition only, never a transaction. The sidecar is an empty ordinary file. The operating system releases its lock when the process exits.
- Checkpoint capture installs its existing persistent fences, acquires the lifecycle lock, then acquires the read-only bbolt locks. Admitted simulations can drain. New simulations and reconciliation writes cannot cross the fence. Reconciliation leaves read-only preflight outside the lifecycle lock and repeats its proof inside its existing write transaction after acquiring it. Capture and reconciliation take the lifecycle lock before the database lock when they need both.
- Investigations bypass the lifecycle lock and read fresh snapshots. File-lock acquisition checks cancellation between nonblocking attempts. A held bbolt lock returns `503` after the 300 ms acquisition budget, subject to scheduler and file I/O timing, without an ETag or stale body. Prior snapshots remain readable between run stages, and a partial run can become visible before its terminal record. Ticket version and commit record still move in one synced transaction. Independent verification still uses a later transaction.

Use the same configured runtime path for the CLI, reconciliation, and checkpoint commands. Keep the adjacent lock file on the same local filesystem. Removing or replacing it while the deployment is active defeats the lifecycle guard. Stop older runtime binaries and external writers before deploying this version. The lock neither coordinates remote hosts nor provides writable restore. Checkpoint restore validation remains read-only and does not need the sidecar.

## Reproduction and acceptance

Build the baseline from a separate checkout and build the candidate using the same Go version. The harness launches the actual CLI and investigation server against disposable bbolt files, uses four independent HTTP readers and one CLI writer at a time, and alternates execution order across trial pairs. Every HTTP `200` must contain the expected authoritative ticket version and run ID. Each successful writer must return the new version. It measures a single simulation over two seconds and repeated simulations over twelve seconds per trial. This isolates runtime file-lock contention from ClickHouse and general service latency.

```sh
python deploy/qualify_runtime_contention.py --baseline /path/to/baseline --binary /path/to/candidate --trials 3
```

Targets for this fixture are at least 99% availability and read p95 below 75 ms in every candidate trial. The regression suite also checks concurrent reads during a paused simulation, read and write cancellation, `503` without a validator under a held bbolt lock, later recovery, fence rejection of new simulation, checkpoint drain and reconciliation serialization. The 300 ms lock budget bounds the ordinary lock wait. It is not a guarantee on kernel I/O or transaction commit duration.
