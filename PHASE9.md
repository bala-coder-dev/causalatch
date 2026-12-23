# Phase 9 · Milestone 1

This milestone adds a durable telemetry profile alongside the demo profile. It starts from `90d93a10cbb6b2142186bf3b30668ee5c40b568e`. Runtime bbolt records still establish mutation outcomes and Phase 8 replay still handles incomplete or contradictory evidence. Queuing telemetry can delay its visibility in ClickHouse.

## Admission and delivery

1. OTLP/HTTP and gRPC enter OpenTelemetry Collector Contrib 0.144.0. HTTP has explicit read and write deadlines, and gRPC caps streams per connection at 16. The memory limiter and resource default run inline. The exporter has its sending queue and retry loop disabled and uses an eight-second HTTP timeout. Collector restarts therefore have no local buffer to recover.
2. The normalizer validates the entire request and applies the existing field and value allowlist before encoding any durable bytes. A request can include up to 4 MiB and 512 input spans, including duplicates. The filtered serialization also has a 4 MiB cap. Four admissions may be in flight and one bbolt write transaction runs at a time. A batch containing a bad span or conflicting identity is rejected in full.
3. A single synced bbolt transaction commits new SHA-256 identity digests, their filtered delivery payload and all accounting. Normalizer success follows the return of that transaction. A duplicate-only request succeeds against already committed identities. The Linux startup also syncs the directory entry for the spool before accepting traffic. New or changed writes that fail admission cannot receive a success response. The normalizer uses 400 for invalid or conflicting evidence and 503 for unavailable or exhausted storage. Clients should retry transport failures or retryable statuses with the same span identity and content.
4. The pinned Collector waits for the normalizer export call to return before finishing HTTP or gRPC export. The durable normalizer sends whole-request errors because this Collector version logs the outbound OTLP partial-success response. A success response confirms spool admission. Client disconnection or a crash after commit can hide that success, and the same batch can be resubmitted. Sources include the pinned [Collector OTLP receiver](https://github.com/open-telemetry/opentelemetry-collector/blob/v0.144.0/receiver/otlpreceiver/internal/trace/otlp.go), [OTLP HTTP exporter](https://github.com/open-telemetry/opentelemetry-collector/blob/v0.144.0/exporter/otlphttpexporter/otlp.go) and [bbolt 1.4.3 commit behavior](https://github.com/etcd-io/bbolt/blob/v1.4.3/README.md).
5. A single worker sends the admitted bytes to ClickHouse using synchronous INSERT. It checks the bound table UUID and expected table layout each time. It removes pending payload only after a complete 200 response with the expected written row count, an empty body and no exception. Ambiguous responses and availability failures keep the bytes queued. Retries use exponential backoff from 250 ms to ten seconds without automatic expiration. Explicit payload parse/type errors move the filtered batch to a private quarantine bucket. The batch still counts against capacity and requires operator review.

Delivery to ClickHouse is at least once for admitted, deliverable payload while storage remains healthy or recovers. A successful insert with a lost response can repeat physically. A permanently rejected payload remains in quarantine and requires intervention. Receipt of telemetry has no bearing on whether a ticket mutation committed.

### Identity and ClickHouse

The identity is the pair `(trace_id, span_id)`. Fixed-width validated IDs form the bbolt key. The SHA-256 digest covers the normalized row encoded by Go JSON, whose map keys are sorted. A retry with changed discarded fields compares equal. A change in the filtered row rejects the entire incoming batch. A concurrent first admission wins at the bbolt write transaction. The comparison and pending write occur in that same transaction. Changes to normalized serialization require compatibility review before deployment with an existing ledger.

The pinned ClickHouse table uses versionless `ReplacingMergeTree`, partitions by `cityHash64(trace_id) % 16`, and sorts by `(trace_id, span_id)`. Replay uses `FINAL` to resolve physically duplicated rows even while merges are paused. In the integration test, six physical rows produced three logical rows. The engine can choose the most recent row for the same sorting key, so the identity ledger and writer isolation protect first-admitted content. Compose exposes neither the database nor the normalizer to the host. The Collector has no storage network membership. The dedicated writer can SELECT and INSERT table rows and read table metadata. The reader can only SELECT table rows. The bootstrap administrator is limited to ClickHouse loopback and must stay privileged. The runtime does not support multiple spool instances writing to the same table or concurrent administrator writes and schema changes. The insert profile enables file and part directory sync. ClickHouse describes the underlying deduplication and insert boundaries in its [ReplacingMergeTree documentation](https://clickhouse.com/docs/engines/table-engines/mergetree-family/replacingmergetree) and [transactional support guide](https://clickhouse.com/docs/guides/developer/transactional).

### Capacity and lifecycle

| Limit | Behavior |
| --- | --- |
| 1,000,000 permanent identities | Reject new identities with backpressure. Idempotent retries keep their previous outcome. |
| 100,000 pending or quarantined spans and 256 MiB of their encoded payload | Reject an entire new batch if it would exceed either limit. |
| 896 MiB bbolt page high-water threshold | Reject new identities when the transaction observes the threshold. File allocation can grow in steps. |
| 1 GiB dedicated host spool quota | Set an enforced volume or filesystem quota outside Compose. Keep ClickHouse on a separate bounded volume. |

The bbolt file reuses free pages. File length can stay at a previous high-water mark when the queue drains. Identities have no expiry, automatic eviction or reset. Track volume space, identity capacity, queue size and the age of its oldest batch. Escalate repeated admission failures, delivery retries and each quarantine event. A safe retirement stops producers, accounts for all pending and quarantined evidence, and retains the original spool/destination pair for its evidence retention period. A new pair requires an empty destination and a new sender identity domain so old retries cannot cross over. Automated rollover, compaction and quarantine replay are outside this milestone.

## Recovery and host controls

- Use a dedicated encrypted Linux filesystem or encrypted volume for the spool and ClickHouse data. Mount an already provisioned spool directory owned by UID 65532 with mode 0700 and a regular bbolt file with mode 0600. The Compose named volumes provide a disposable test layout. Override the storage mount for deployments and check that flushes reach persistent media. Set quota and monitor free space on both stores. A long sequence of uncertain ClickHouse responses can retain multiple physical copies until merges run.
- Provision volume keys through the deployment secret store or KMS. Separate operator key administration from application access and restrict the unlocked mounts to the ingestion service and authorized host administrators. Protect snapshots, exported evidence and their key material with encryption at rest and separate access controls. Keep the ClickHouse writer file private and accessible to the normalizer UID. Configure distinct reader and writer credentials using [the XML template](deploy/durable-users.xml.template).
- Disable host swap for the telemetry processes and disable host core-dump collection. The Collector and normalizer also run with a zero core limit and no container swap allotment. Keep telemetry collectors free of debug exporters, request-body logging and traffic recording. Raw OTLP exists in process memory until filtering. Treat even filtered IDs, digests and timestamps as protected evidence and use only sanitized operational logs.
- Keep quarantine on the protected spool volume. Limit inspection to authorized operators using a read-only copy under the same encryption and permissions. Treat a quarantine alert as incomplete delivery. Avoid removing a quarantine record, resetting a ledger or editing a ClickHouse row to clear an alert.
- After a downstream outage, restart ClickHouse with its original volume and UUID. Every durable process verifies the original destination before opening its ingestion listener or starting delivery. During a temporary startup outage the process keeps the validated spool open and retries with bounded backoff. A running process that already verified its destination continues bounded outage buffering. The worker verifies the destination before inserts and probes every five seconds while idle. A successful lookup that shows a different UUID or no matching table blocks admission and records the mismatch in the spool. A later outage cannot clear that record. A positive match of the original table clears it. These checks detect a replacement after an observation. Privileged concurrent ClickHouse DDL remains outside the deployment contract.
- After a normalizer or Collector crash, restart with the original volume and let clients retry requests with uncertain receipts. Startup checks every ledger entry and compares both queues with durable accounting. It verifies each outstanding payload against its ledger digest. An empty or inconsistent file fails startup. A synced `.initialized` marker prevents reinitializing a missing file on a known volume. Existing valid spools acquire the marker only after validation. Preserve the original directory if startup fails. A fresh spool still requires an empty destination. Complete loss of both the spool and its marker is indistinguishable locally from a fresh volume if ClickHouse is also empty. Verify volume identity during deployment and recovery.
- The mismatch takes effect when the worker activates the block under the same writer gate used by admission. An admission that already holds the gate can finish first. Once activated, the block remains in effect in the running process even if the bbolt marker write fails. An offline restart waits for fresh destination verification even if the mismatch marker could not be synced. A previously persisted block is cleared only after the original table matches and the marker clear commits.
- An administrator can stage the worker against a cold table and validate the configuration before switching producers. Returning to the previous demo profile means pointing producers and consumers to that independent environment. Preserve the durable spool and its warehouse together for investigation. Database backup/restore implementation and mutation reconciliation remain outside this milestone.

## Reproduction

```sh
go test -race -count=1 ./...
go vet ./...
go mod verify
CAUSALATCH_LEDGER_BENCH=1 go test -count=1 -v ./internal/telemetry -run '^TestDurableLedgerGrowth$'
docker run --rm --mount "type=bind,source=$PWD,target=/src,readonly" -w /src golang:1.27.5-alpine sh deploy/test-durable-host.sh
```

For a disposable Linux Compose test, use a fresh credential directory and an unused `causalatch-durable` project.

```sh
export CAUSALATCH_DURABLE_FIXTURES="$(mktemp -d)"
sh deploy/test-durable-compose.sh configure
export CAUSALATCH_DURABLE_USERS_FILE="$CAUSALATCH_DURABLE_FIXTURES/users.xml"
export CAUSALATCH_DURABLE_PASSWORD_FILE="$CAUSALATCH_DURABLE_FIXTURES/writer"
export CAUSALATCH_DURABLE_READER_FILE="$CAUSALATCH_DURABLE_FIXTURES/reader"
docker compose -f compose.durable.yaml up -d --build --wait
CAUSALATCH_DURABLE_INTEGRATION=1 go test -race -count=1 -v ./internal/telemetry -run '^TestDurableComposeRecovery$'
```

The process test kills a subprocess before commit and after a receiver 200. The Compose test kills the normalizer and Collector during an outage and subsequently checks ClickHouse. The separate host test cuts power to a disposable QEMU Linux guest from outside the guest and boots a second instance against the same ext4 disk, with no guest shutdown before the cut. It checks a cut before commit and after a receiver 200. The VM test exercises guest-kernel and filesystem recovery. Qualification of any deployment's physical hardware, controller flush behavior and encrypted storage setup still requires a site-specific power-cut drill.

The corrected Compose test exchanges the writer table with a real replacement, verifies that both running admission and startup reject it, and restores the original table. Separate fixtures exercise the identity, pending-span, serialized-byte, and bbolt high-water thresholds without exhausting the other three limits. The host harness also mounts a separate ext4 disk with a 256 KiB hard quota for UID 65532. It verifies kernel `EDQUOT` with and without the spool, checks the receiver's 503, and reopens the spool to verify the previous acknowledgement. Startup scans the permanent ledger and retained payloads. It can verify the structure and length of a delivered digest after its payload has been reclaimed.

## Local evidence

The QEMU harness observed `CAUSALATCH_GUEST_CUT_before` and `CAUSALATCH_GUEST_OK_recover-before`, then `CAUSALATCH_GUEST_CUT_after` and `CAUSALATCH_GUEST_OK_recover-after`. The first reboot recovered no uncommitted identity. The second recovered both acknowledged identities and their filtered payload.

The ledger measurement ran with Go 1.27.5 on Linux/amd64 in Docker Desktop on an Intel Core i5-12450H. It used batches of at most 512 synthetic rows with one identity per trace and removed each pending batch after modeling a verified insert. File and page measurements include bbolt overhead and space held for reuse. The cumulative timing includes admission and delivery bookkeeping. The test does not measure ClickHouse throughput.

| Identities retained | bbolt file bytes | bbolt page high-water bytes | Cumulative time |
| ---: | ---: | ---: | ---: |
| 100,000 | 33,603,584 | 20,406,272 | 1.971 s |
| 500,000 | 101,199,872 | 101,105,664 | 9.814 s |
| 1,000,000 | 202,170,368 | 201,744,384 | 19.595 s |

At one million identities the test retried an existing identity successfully and confirmed that the next new identity was rejected. The current workload leaves capacity for pending deliveries. Other identity orders and payload sizes can change file utilization.

## Full-scale final qualification

Run `python3 deploy/qualify_phase9.py --trials 5 --out data/phase9-qualification` from a clean candidate checkout with Docker Compose and Go on the PATH. The output directory must be new. The runner exports the accepted baseline and the candidate SHA, applies the same test-only harness to both exports, and alternates revision order. Each paired trial compares the same seeded OTLP rows, polling concurrency, and restart injection. Each side starts from a separate disposable ClickHouse volume. The three workloads run in a fixed order within each trial.

The runner records Go test events, fixture and image metadata, service logs, container state, and available ClickHouse exception records for each workload. Its report includes the configured concurrency, request percentiles and throughput, observed status codes, and sampled resource use. The restart scenario records phase durations and evidence recovery checks. Its individual stage durations do not serve as population latency percentiles. Docker resource values are sampled peaks.

The qualification workflow runs three paired trials. It retains results for every planned workload and evaluates the job using every trial status. A failing assertion stays a failure even when the next planned trial passes. The acceptance thresholds in the historical tests still apply.
