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

## Results

The candidate was `24f74b39d7c2af0893f89d4aebcb10af312c9e08`. The local comparison used Windows/amd64, Go 1.27.5 and three paired trials per workload. Latencies, throughput, and writer duration below are medians of trial summaries. Availability shows the observed trial range. The harness includes unsuccessful reads in latency percentiles and checks the evidence body on successful responses.

| Workload | Revision | Read availability | Read p50 / p95 / p99 | Reads/s | Writer p50 | `503` count |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| One simulation | Baseline | 86.05–86.67% | 2.44 / 271.72 / 286.60 ms | 43.50 | 1,182.67 ms | 36 |
| One simulation | Candidate | 100% | 2.24 / 18.66 / 57.11 ms | 87.00 | 1,375.72 ms | 0 |
| Sustained 12 seconds | Baseline | 12.72–17.24% | 254.13 / 274.21 / 285.35 ms | 14.42 | 1,176.59 ms | 445 |
| Sustained 12 seconds | Candidate | 99.50–100% | 2.19 / 21.39 / 84.09 ms | 84.25 | 1,354.57 ms | 5 |

The candidate met both read targets in every trial. Short bbolt write transactions still compete with fresh read snapshots. Repeated opens around the existing synced commits add writer cost. In this fixture the sustained run count fell from 11 to 9 per trial, and median writer duration increased by about 15%. Workloads with deliberately prolonged exclusive file locks can still return `503`. The benchmark exercises a single local writer, short synthetic runs and local storage. It does not establish a production service-level guarantee for prolonged overload or slow storage.

An additional 30-second paired run produced 37 successful reads out of 418 on the baseline and 2,597 out of 2,597 on the candidate. Read p95 was 273.49 ms versus 19.95 ms. The writer completed 26 runs on the baseline and 22 on the candidate. The raw local benchmark logs are `data/phase9-perf1/final-paired.jsonl` and `data/phase9-perf1/30s-pair.jsonl` in this workspace.

The checkpoint integration test also verifies that a privileged capture leaves the lifecycle lock owned by the source database user, so normal source recovery can reopen it. Local Go unit tests, formatting, vet, and module verification passed. The runtime contention tests passed eight repeated local runs. The CI performance job passed `go test -race -count=1 ./...` and live regressions. [Performance CI](https://github.com/bala-coder-dev/causalatch/actions/runs/51928956432/job/160553329624) · [Checkpoint evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51928956432/artifacts/17905370094)

Both complete workflows passed on the candidate SHA. The inherited full-scale Phase 9 harness uses comparator `887c134967ffb3c1b349b9812a13cbef6323aa50`. Phase 5 at 10K spans, Phase 7 at 20K spans, and Phase 8 restart during an active read each passed all three pairs, for 18 successful workload runs. [Telemetry CI](https://github.com/bala-coder-dev/causalatch/actions/runs/51928956447) · [Console CI](https://github.com/bala-coder-dev/causalatch/actions/runs/51928956432) · [Full-scale trial evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51928956432/artifacts/17903929378)
