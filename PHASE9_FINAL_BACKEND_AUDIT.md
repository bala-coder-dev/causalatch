# Phase 9 final backend engineering audit

## 1. Executive engineering assessment

Audited `bala-coder-dev/causalatch` on `phase-9/production-readiness` at `e3565c5ae91475d43f6c3a40dd637c7f6293a5d6`. The audit inspected the checked-in runtime, Go packages, SQL and Compose definitions, deployment scripts, CI jobs, and prior phase evidence. All new fault observations used synthetic data and temporary files. This report is the sole tracked change.

The tested mutation, durable ingestion, reconciliation, and checkpoint flows preserve the authority boundary between bbolt and telemetry. Two high-priority gaps block a backend freeze. Loss of the configured runtime database can produce a healthy HTTP validator. The repository also lacks a qualified packaged path that connects authenticated investigations to the durable ClickHouse topology with a dedicated reader credential. No P0 defect was established in the reviewed configuration. The audit provides engineering evidence and does not confer security certification.

## 2. Architecture review

| Boundary | Current behavior and audit assessment |
| --- | --- |
| Runtime and ticket lifecycle | The runtime is a local synthetic CLI. The run ID keys an independent ticket version. Policy and dispatch share a bbolt transaction, execution is separate, and commit updates the ticket and writes its record atomically. Verification independently reads the persisted version in a later transaction. The deadline governs dispatch admission. External ticket APIs, an external operation idempotency key, and a shared ticket lifecycle across runs are outside this implementation. See `incident.go`, `main.go`, `model.go`, and `telemetry_runtime.go`. |
| Authoritative bbolt and reconciliation | Runtime records are keyed by run and record ID. Exact replays of existing record bytes are harmless and conflicting writes roll back. The operator CLI uses a read-only preflight and then rechecks the same proof in a write transaction before appending at most one canonical verification. Replay and reconciliation use the same mutation proof. Reconciliation has no telemetry dependency or dispatch path. See `evidence_store.go`, `reconciliation.go`, `reconciliation_command.go`, and `internal/replay/mutation.go`. |
| Ingest and warehouse | The durable Collector forwards synchronously to the normalizer. The normalizer validates and filters before a synced ledger, payload and accounting commit. Delivery verifies the configured endpoint and table UUID, retries identical bytes, and retains permanently rejected payloads in quarantine. ClickHouse resolves physical duplicate identities with `FINAL`; first-admitted payload integrity depends on the ledger and exclusive writer topology. The default demonstration profile has different delivery and identity semantics. See `compose*.yaml`, `deploy/collector*.yaml`, `deploy/001-spans.sql`, and `internal/telemetry/`. |
| Investigation and graph | The read API loads fresh, independent bbolt and ClickHouse observations. Bounded projections merge parent edges, waits, span links and claimed correlations without allowing telemetry to prove a mutation. Cache hits compare fresh evidence before reusing a response or validator. Incomplete ClickHouse transport is rejected using both framing and declared row counts. See `internal/replay/{http,project,graph,snapshot_cache}.go` and `internal/telemetry/read.go`. |
| Checkpoint and restore | Capture fences bbolt writers, stops and isolates the designated Compose writers, and holds both bbolt locks through the native ClickHouse backup. Publication requires component hashes and a separately protected catalog. Restore stages new files and an isolated ClickHouse volume, validates the original UUID and logical rows, and preserves overlap between inserted rows and pending payload. Mismatched spools remain flagged, and writable promotion fails closed. See `checkpoint.go`, `internal/storefence/`, and `deploy/checkpoint.py`. |
| Auth and operational boundaries | The standalone API requires loopback. The console wrapper checks Host, Origin and session on API routes. Operator commands use OS access to files and to Docker. The durable storage network separates the Collector from ClickHouse, and the durable profile defines dedicated reader and writer grants. See `investigation_server.go`, `internal/console/session.go`, and `deploy/durable-users.xml.template`. |

## 3. Data integrity findings

**DI-1 · P1 · Configured runtime storage loss can revalidate an investigation.** `evidence_store.go:20` maps a missing database file to `ErrNotFound`, and `readRuntimeEvidence` does the same for a missing records bucket. `internal/replay/project.go` interprets that error as an absent incident and can construct a telemetry-only view. `internal/replay/http.go` can then return its previous ETag. A disposable Go audit fixture opened a valid empty runtime store, supplied one valid telemetry span and observed `200` with a validator for a run absent from the runtime store. After closing and removing only that temporary database, a conditional read observed `304` with the same validator. This violates the failed-evidence-read invariant and can conceal a missing volume or incomplete restore. Classify configured storage absence and malformed storage separately from a missing run. Require `503` without a validator after either failure, and qualify both incident detail and list behavior after store recovery.

**DI-2 · P2 · Graph completeness can disagree with a recorded missing link.** `internal/replay/graph.go` emits `missing_span_link`, while the completeness checks in `internal/replay/project.go:190` omit it. A disposable projection fixture with an authoritative terminal and one span referencing an absent linked span observed `missing_span_link=true` and `explanation.complete=true`. The mutation verification flag is independent. Clients can still read an incomplete causal graph as complete. Define whether `complete` represents causal evidence or just selected terminal and mutation evidence. Apply one definition to the API contract and add coverage for missing links and optional cross-trace links.

In the existing qualification cases, duplicate runtime IDs did not dispatch twice, conflicting mutation records did not overwrite the original record, and aborted transactions did not advance ticket versions. Reconciliation preserved `UNKNOWN` when independent proof was absent and appended at most one verification on eligible evidence. Durable admission preserved queue and quarantine accounting across retries, process exits and restart. These conclusions apply to the tested synthetic runtime and configured writer boundary.

## 4. Security findings

**SEC-1 · P1 · The shipped authenticated console does not use the durable reader identity.** `compose.console.yaml:12` sets `CLICKHOUSE_USER: default`, while `deploy/durable-users.xml.template` confines the durable `default` identity to ClickHouse loopback. Resolving the two Compose files together with disposable placeholder paths showed the console on the storage network, `default` for its reader and `spool_writer` for the normalizer, with no published ClickHouse port. `investigation_server.go:32` accepts a reader password through process environment only. The qualified browser and durable jobs use separate topologies, leaving the supported least-privilege end-to-end investigation path without packaged configuration or a live release assertion. Provide a single explicit durable investigation configuration using `spool_reader` and a private password-file input. Qualify authenticated reads on it and verify that the reader has no write access. Keep the current loose profile explicitly local and demonstrative. [OWASP Authorization Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Authorization_Cheat_Sheet.html)

**SEC-2 · P2 · The demo operator identity and login budget are shared.** `internal/console/session.go:34` configures a single password and the session code keeps one process-wide failed-login window. `compose.console.yaml:9` supplies the password as an environment variable. The wrapper protects every investigation API route, bounds session state, and sets HTTP-only and SameSite cookies, with Secure enabled for HTTPS. The current design suits a local operator deployment. A shared deployment has no per-operator attribution, centrally managed credential rotation, or independent login budget. Set a deployment boundary or add a supported identity proxy, role mapping and a managed secret input before shared use. [OWASP Session Management Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet)

The reviewed API restricts run IDs and binds them into the ClickHouse parameter. Query column choices come from fixed code. The checkpoint wrapper passes process arguments as arrays, uses fixed archive filenames, and sends authenticated DDL to an isolated server only after component and catalog checks. Checkpoint and catalog permissions rely on trusted host administration and separate storage protection. The audit used source inspection and configuration resolution for these controls, with no live adversarial testing or dependency vulnerability certification.

## 5. Performance findings

The inherited qualification runner uses Go 1.27.5, Docker Compose, pinned ClickHouse `25.8.15.35`, identical harness files and fixtures across revisions, and three alternating trial pairs. The historical comparator in that harness is `887c134967ffb3c1b349b9812a13cbef6323aa50`. Figures below are medians of trial summaries from the first successful run on the audited revision. The fresh reruns on the same SHA are recorded in section 8. [Original paired trial data](https://github.com/bala-coder-dev/causalatch/actions/runs/51370116704/artifacts/17679461085)

| Workload | p50/p95/p99 ms, baseline → audited | Throughput or recovery, baseline → audited |
| --- | --- | --- |
| Phase 5, 10K spans persisted | — | 20,913 → 20,855 spans/s |
| Phase 5, incident detail | 15.56/17.48/51.76 → 16.07/17.78/51.23 | 59.63 → 57.99 requests/s |
| Phase 7, 20K spans, one polling client | 24.96/27.01/27.90 → 24.37/26.63/26.80 | 39.83 → 39.86 requests/s |
| Phase 7, 20K spans, four polling clients | 48.22/56.42/58.62 → 46.86/56.92/59.62 | 78.06 → 77.70 requests/s |
| Phase 8, restart during an active read | — | 872.14 → 868.09 ms to recovered response |

Sampled median trial peaks for candidate ClickHouse were 273.7 MiB for 10K ingestion, 327.8 MiB for 20K polling, and 326.7 MiB for restart. Each poll still executes a read using `FINAL`; prior Phase 7 measurement found one query per poll. The reader projects needed fields, caps server query memory/time, and rejects responses exceeding byte, span and dependency caps. The one-entry cache saves repeated graph/JSON projection after reading fresh inputs, so unrelated incident traffic competes for four shared request slots. The three trials qualify the fixtures and give limited evidence about service-level tails or sustained resource usage.

Local Windows/amd64 Go 1.27.5 benchmarks on an Intel i5-12450H used ten iterations per case. A whole synthetic run with clock waits removed took 22.87 ms and allocated 150 KiB. A bbolt open-and-read took 3.56 ms. Reconciliation took 2.62 ms for a first verification and 111.08 ms with 42.39 MiB allocated near the 20K-record cap. `BenchmarkNormalizeBatch` took 0.451 ms and allocated 100 KiB. These are benchmark averages. The synthetic run includes multiple transactions, so it does not establish a per-transaction duration. The reconciliation benchmark times the transaction path, not CLI startup and preflight. Source cases are in `phase5_benchmark_test.go`, `reconciliation_benchmark_test.go`, and `internal/telemetry/benchmark_test.go`.

Linux/amd64 Docker microbenchmarks on the same machine used `-benchmem -benchtime=3x`. Phase 7 graph construction took 11.77 ms and 5.83 MiB allocated at 10K spans, and 29.64 ms and 11.67 MiB at 20K. Projection plus JSON at 20K took 84.49 ms, allocated 71.53 MiB and produced 9.33 MiB of JSON. Conditional polling at 10K took 2.50 ms with 31 allocations against the in-memory fixture. Direct 50K and 100K graph benchmarks took 54.76 ms and 137.58 ms. Those direct benchmarks bypass the HTTP evidence cap and establish no supported API limit or concurrent peak memory.

The original successful checkpoint run for this SHA backed up 2 incidents, 2 ClickHouse rows, and 3 spool identities in 5.59 s and restored them in 4.13 s. Operator peak RSS was about 43.8 MiB for both, excluding ClickHouse. The fresh durable job measured ledger files of 32.04, 112.43 and 192.96 MiB at 100K, 500K and 1M identities respectively. Cumulative fixture times were 0.358, 1.834 and 3.611 s. That fixture removes delivered payloads locally and does not measure warehouse throughput. It validates capacity separately from pending bytes, backlog spans and filesystem quota. Full-size warehouse backups, extended soak under background merges, long-term retained data growth and quota performance on a deployment's physical media remain unmeasured. [Original checkpoint evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51370116704/artifacts/17678368724) · [Fresh durable job](https://github.com/bala-coder-dev/causalatch/actions/runs/51370116704/job/158723422737)

**PERF-1 · P2 · Busy or idle runtime writers block all investigations of that database.** The writable runtime handle is held by `main.go` through the invocation, while `evidence_store.go:37` must acquire a bbolt read lock. A disposable test wrote an incident, left the writer handle idle, and requested the existing incident. It observed `503` after 272 ms, then `200` once the handle closed. This preserves integrity and makes normal runtime activity a potential availability issue. Measure sustained mixed read/write load and define an acceptable service objective. If required, use a bounded shared store owner or shorter writer lifetimes after reviewing transaction and checkpoint fencing semantics.

## 6. Reliability findings

**REL-1 · P2 · Durable readiness and metrics omit delivery backlog and exhaustion.** `internal/telemetry/receiver.go:46` checks that the spool is bound and its mismatch flag is clear. The durable success branch returns before the stored-span counter update at line 151, and `internal/telemetry/delivery.go` updates pending accounting without registering delivery metrics. The source has no readiness or metric signal for delivery age, identity capacity, pending bytes, or quarantine depth. During intended outage buffering the readiness result can remain healthy when delivery is stalled, and operators cannot use the existing stored counter to track durable warehouse progress. Keep admission readiness separate from delivery and expose bounded aggregate gauges and counters for capacity, backlog age, retries, and quarantine, with alert conditions.

**REL-2 · P2 · Failed checkpoint restores can leave allocated volumes and staging files.** `deploy/checkpoint.py:308` allocates a volume before native restore. The cleanup stops the isolated container and writes `investigation.json` only on success. The script has no guarded reclamation operation for incomplete volumes and a process interruption can bypass in-process cleanup. The interruption and schema rejection fixtures confirm that no investigation is published; source inspection shows no failed-volume removal. Repeated partial restores can use disk space and leave sensitive staged evidence. Record staged resource ownership durably before opening resources and design an explicit cleanup command that checks the investigation ID, labels and active owners.

Process tests cover interrupted runtime transactions, crashes before and after reconciliation commits, and spool crashes around admission. Compose covers delayed and duplicate telemetry, destination replacement and verification after outage, interrupted reads, and investigation-only checkpoint recovery. QEMU exercises Linux guest power cuts and a real ext4 quota. Those checks do not substitute for a physical power-loss drill on deployment storage. Capture still requires the original matching ClickHouse table, an authorized Docker host, and external coordination of other supervisors and producers. Restore intentionally provides investigation-only recovery.

## 7. Code quality findings

**CODE-1 · P3 · Store format validation is repeated and inconsistent across readers.** `model.go` initializes the `runs` bucket, and `checkpoint.go` and `reconciliation.go` require it, but current run lookup and listing use the `records` bucket. The API, reconciliation and checkpoint paths apply different structural checks. DI-1 is one observed consequence of inconsistent error classification. Document the persisted format and consolidate compatible read-only validation while retaining checks specific to recovery. Preserve legacy bucket compatibility until explicitly reviewed.

The source review found context deadlines on HTTP reads, bounded admission and replay, serialized bbolt writers, deferred cleanup of workers and handles, generic public API errors, typed integrity issues, and no evidence of a lock-order inversion in exercised paths. The race suite does not establish absence of goroutine leaks under every workload. The checkpoint row digest uses bounded streaming chunks, but the stream loop in `deploy/checkpoint.py:132` lacks an independent execution deadline. Add a cancellable bound and measure successful and interrupted warehouse capture as part of REL-2.

## 8. Tests and CI evidence

Local formatting check (`gofmt -l` for all tracked Go files), `go test -count=1 ./...`, `go vet ./...`, and `go mod verify` passed. `go test -race -count=1 -cover ./...` passed in a Linux/amd64 Go 1.27.5 container. Statement coverage was 60.1% for the runtime package, 73.3% for the console wrapper, 90.9% for replay and 80.1% for telemetry. Package-level coverage does not include dependency instrumentation or Compose runs. The disposable local observations in DI-1, DI-2, and PERF-1 passed their assertions of the current behavior. The resolved Compose configuration in SEC-1 used test placeholders and started no services. No accepted implementation file was modified.

Both complete workflows were rerun on audited SHA `e3565c5ae91475d43f6c3a40dd637c7f6293a5d6` and passed. The report-only commit is separate from the audited backend. [Telemetry CI, attempt 2](https://github.com/bala-coder-dev/causalatch/actions/runs/51370116694/attempts/2) · [Console CI, attempt 2](https://github.com/bala-coder-dev/causalatch/actions/runs/51370116704/attempts/2)

| Fresh job | Verified scope |
| --- | --- |
| Telemetry Go and Compose | Formatting, tests, vet, module verification, live OTLP and incident reconstruction. |
| Console and performance | Live backend and browser regression suites, exact `go test -race -count=1 ./...`, load and replay benchmarks, Phase 5–8 smoke regressions, and reconciliation during ClickHouse outage. |
| Durable ingestion | Collector configuration, process crash recovery, uncertain delivery acknowledgement, mismatched destination recovery, spool admission and accounting tests, Linux guest power cuts, ext4 quota, and growth through one million identities. [Job log](https://github.com/bala-coder-dev/causalatch/actions/runs/51370116704/job/158723422737) |
| Checkpoint and restore | Healthy and mismatched fixtures, interrupted capture and restore, stale and corrupt artifacts, incompatible schema and UUID, repeat delivery and restart. [Checkpoint evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51370116704/artifacts/17679721900) |
| Phase 9 paired qualification | Phase 5 10K spans, Phase 7 20K spans, and Phase 8 restart during active reads each passed all three trials on both revisions, for 18 successful workload runs. [Trial evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51370116704/artifacts/17681255556) |

## 9. Critical and high-priority defects

| Severity | Finding | Release consequence |
| --- | --- | --- |
| P0 | None established | The reviewed evidence supports no P0 classification. |
| P1 | DI-1, missing-runtime false revalidation | The existing regression suite passes while a lost runtime store can still be reported as unchanged. |
| P1 | SEC-1, missing packaged durable reader integration | The checked-in authenticated console and durable ingest profiles do not establish a qualified least-privilege path together. |

## 10. Remaining technical limitations

There is no atomic snapshot across bbolt and ClickHouse during live reads. An accepted delivery may coexist with pending evidence after an uncertain acknowledgement. ClickHouse replacement semantics rely on one authorized writer and immutable span identities. The permanent ledger has a fixed capacity and requires operator-managed lifecycle and retirement. Checkpoint recovery assumes a trusted single Linux Docker host, the pinned image and original table identity, independent catalog protection, storage encryption and administrative key controls. Investigation restore offers no writable promotion. Long-duration load, production-size checkpoints, site-specific power-loss behavior, and shared operator identity availability remain unqualified.

## 11. Recommended corrective actions

1. Correct runtime-store failure classification and add list/detail, ETag, disappearance and rollback/recovery regressions.
2. Add the durable authenticated reader topology and gate it with an end-to-end Compose test using separate reader and writer credentials.
3. Decide causal completeness semantics and runtime read/write service objectives using the reproduced cases.
4. Qualify delivery and capacity alerts, and add bounded recovery resource cleanup with interruption tests.
5. Repeat both complete workflows after approved changes and verify security and resource limits under the supported topology.

## 12. Backend freeze recommendation

C. NOT READY — significant engineering gaps remain.

## 13. P1 remediation and review evidence

Sections 1–12 record the original audit of `e3565c5ae91475d43f6c3a40dd637c7f6293a5d6`. Its report commit `827a07606c018bb8a43270a6a7da24afb11f451f` remains in the branch history. The remediation candidate is `7328770eb46b19c4e9b4a37940bc9e22ce0ebc13`. Backend freeze status awaits independent technical review.

### Runtime storage and conditional HTTP (DI-1)

The API discarded the distinction between a missing database file and a missing run. A telemetry-only response could therefore reuse its previous ETag after losing the authoritative store. The reader now opens the configured bbolt file directly in read-only mode. File-open failures propagate to the API, and the read transaction requires the records, tickets, and conflicts buckets. The list path propagates storage errors as well. A missing store or required bucket yields `503` with `{"error":"evidence unavailable"}` and no ETag. If a healthy store has no record for a valid run, existing telemetry-only and `404` behavior remains available as appropriate.

`TestInvestigationRuntimeStoreUnavailable` exercises matching and stale validators against a healthy store, a missing run, a missing file with and without a prior validator, an incomplete bbolt schema, and recovery after moving the original file back. It checks response status, body, ETag, the absence of warehouse reads on runtime failure, and that investigation neither creates missing files nor changes the recovered database bytes.

### Packaged durable investigation reader (SEC-1)

The local demo console was configured as ClickHouse `default`, but the durable server only permits that user from ClickHouse loopback. The durable console override now uses `spool_reader` from the existing durable user configuration and mounts only the reader credential as a Compose secret. The grant remains exactly `SELECT ON causalatch.spans`. The console mounts runtime evidence read-only and joins the internal storage network. A separate bridge serves its host-loopback port. The Collector, normalizer, writer privileges and demonstration profile retain their existing configuration. [Docker networking model](https://docs.docker.com/engine/network/)

The investigation server reads `CLICKHOUSE_PASSWORD_FILE` when supplied. It requires a dedicated user, bounds the file read, and fails startup for a missing, empty or invalid secret or simultaneous environment password. It disables redirects in file-backed mode. The legacy demonstration and standalone paths retain their existing environment-only credential handling.

Run the packaged topology with `docker compose -f compose.durable.yaml -f compose.console.durable.yaml up -d --build`. Supply the durable users configuration and writer secret already required by the durable profile, set `CAUSALATCH_DURABLE_READER_FILE` to the private reader credential file, and set `CAUSALATCH_CONSOLE_PASSWORD` separately for application authentication. The reader file and the existing `causalatch.db` must be readable by the configured console UID. `CAUSALATCH_CONSOLE_DATA_DIR` overrides the default `./data` directory, and `CAUSALATCH_CONSOLE_UID` and `CAUSALATCH_CONSOLE_GID` can match existing evidence ownership.

`TestDurableComposeInvestigation` runs against the actual packaged console. It requires anonymous reads to return `401`, authenticates through the console session endpoint, reads existing bbolt evidence, publishes new runtime telemetry through the Collector and writer, and reads it back through the console. It checks the running container's reader identity and sole database credential, requires a credential-free ClickHouse request from that same container to be rejected, and checks exact reader grants. The existing durable integration test in the same deployment verifies that the reader receives a permission error for INSERT and that the writer still admits and delivers telemetry.

### Changed files

| File | Remediation |
| --- | --- |
| `evidence_store.go` | Preserve authoritative storage failures and require the runtime evidence buckets during reads. |
| `investigation_test.go` | Assert conditional HTTP behavior, storage side effects, and recovery. |
| `investigation_server.go` | Load bounded file-backed ClickHouse credentials for the reader. |
| `compose.console.durable.yaml` | Package the console with the dedicated reader secret in the durable topology. |
| `console_demo_test.go` | Verify the mounted console, authentication, actual ClickHouse reader identity, and the durable writer-to-reader path. |
| `phase7_live_test.go` | Use a healthy, initialized empty store in the existing telemetry-only replacement and validator test. Preserve its request and response assertions. |
| `.github/workflows/phase-4.yml` | Start the packaged durable console in the existing durable job and run its integration test. |
| `PHASE9_FINAL_BACKEND_AUDIT.md` | Record the implementation, qualification evidence, and review limits. |

### Qualification and remaining limits

The initial Console CI run found that the Phase 7 replacement test used a nonexistent store as its fixture for a valid telemetry-only investigation, and the durable console could not serve its host-loopback port while connected only to the internal storage network. The follow-up uses a healthy empty store for that test, gives the console a separate access bridge, and waits for host-loopback connectivity before invoking the authenticated test. [Initial Console CI](https://github.com/bala-coder-dev/causalatch/actions/runs/51923996544)

The next run authenticated the console successfully and exposed a second fixture issue. The synthetic run started at Unix epoch zero. Durable timestamp validation rejected that OTLP batch with HTTP `400`, so no telemetry was available to the console. The corrected fixture uses a current-time clock and preserves production admission checks. The next run read both evidence streams, but its ClickHouse query-log assertion had no matching entry. The final test verifies identity, secret wiring and access denial directly on the running console container, alongside the end-to-end read and exact grants. [Timestamp fixture run](https://github.com/bala-coder-dev/causalatch/actions/runs/51924342331) · [Query-log assertion run](https://github.com/bala-coder-dev/causalatch/actions/runs/51924699722)

Both complete workflows passed on the exact candidate SHA. [Telemetry CI](https://github.com/bala-coder-dev/causalatch/actions/runs/51925007897) · [Console CI](https://github.com/bala-coder-dev/causalatch/actions/runs/51925007889)

| Verification | Evidence on the candidate |
| --- | --- |
| Go formatting, unit suite, vet and module verification | `gofmt -l` was empty. `go test -count=1 ./...`, `go vet ./...` and `go mod verify` passed locally and in CI. |
| Linux race and performance regression | `go test -race -count=1 ./...` passed. Live Phase 5–8 regressions, the Phase 7 duplicate and same-count replacement check, and reconciliation during ClickHouse outage passed. [Performance job](https://github.com/bala-coder-dev/causalatch/actions/runs/51925007889/job/160540895096) |
| Full Compose and packaged durable console | Telemetry pipeline and incident reconstruction passed. Console and browser regressions passed. `TestDurableComposeInvestigation` passed under race detection in 0.44 s, alongside the existing durable writer and denied reader INSERT tests. Guest power cuts, filesystem quota and ledger capacity also passed. [Durable job](https://github.com/bala-coder-dev/causalatch/actions/runs/51925007889/job/160540895120) |
| Checkpoint recovery | Healthy and mismatched spool restore, original UUID and endpoint checks, pending overlap and failure injection passed. [Checkpoint evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51925007889/artifacts/17902343903) |
| Phase 9 paired qualification | Phase 5 at 10K spans, Phase 7 at 20K spans, and Phase 8 restart during active reads each passed all three trials on both the historical qualification comparator `887c134967ffb3c1b349b9812a13cbef6323aa50` and the final candidate, for 18 successful workload runs. [Trial evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51925007889/artifacts/17903228306) |

Live bbolt and ClickHouse reads still lack a shared transaction. Existing investigation-only checkpoint and single-operator console constraints apply. The audit's other findings remain outside this P1 correction.

## 14. Post-PERF-GATE-01 backend review

This review starts at `4780aee443fdd41e7e1f93c01c7d21d9d7949bf7`. Sections 1–13 describe earlier snapshots. In particular, the single shared password and the table-wide reader grant in those sections predate SEC-2 and SEC-3.

### DI-2 causal completeness

The original fixture exposed a real classification error. Graph projection diagnosed `missing_span_link`, and the explanation ignored that diagnosis. Commit `5b9b8d696b2c3c3f6984d7452840ddfef6744883` already corrects both sides on this branch. `combine` distinguishes absent targets in observed traces from references outside the run's telemetry snapshot. `project` treats the first as a completeness failure. This review retains that implementation and extends regression coverage for missing runtime parents, conflicting span identities and the exact `UNKNOWN` mutation outcome when independent verification is absent.

`explanation.complete` is relative to a single bounded investigation read. It requires authoritative runtime evidence with one uncontradicted terminal record, spans from a successful telemetry read or deliberately disabled telemetry, resolved proof for recorded mutation requests, and agreement between the latest commit and the observed ticket version. Missing runtime parents or waits, missing span parents or in-scope link targets, parent cycles and conflicting span, seed or mutation identities prevent completeness. An OpenTelemetry target is in scope when at least one span from its trace appears in the snapshot. An absent target in that trace emits `missing_span_link`. A target in an entirely absent trace emits `missing_external_span_link`, with no inferred edge or additional warehouse query. A resolved cross-trace link remains an edge. Completeness cannot establish that unseen, unreferenced evidence was ever emitted or that both stores were observed atomically.

The authoritative terminal outcome and independent verified mutation proof can remain valid when the graph is incomplete. Conversely, a graph with all its links resolved cannot supply a missing bbolt proof. Required evidence read failures still follow the API error path. In particular, a missing configured runtime store prevents warehouse access and returns `503` without an ETag. A healthy store with a missing incident remains a separate case. Telemetry outage can return runtime evidence with completeness false and no ETag.

### Finding dispositions

| Finding | Classification | Basis and boundary |
| --- | --- | --- |
| DI-1 | Remediated | Read-only runtime open and structural validation precede warehouse and validator handling. The runtime-store regression removes and restores a real bbolt file and checks status, validator, body and storage side effects. |
| SEC-1 | Remediated | The durable console selects `spool_reader` via a private mounted password file. The grant lists the ten replay columns in `causalatch.spans`. The packaged tests exercise the real principal and denials for writes, unrelated data and administration. |
| PERF-1 | Accepted limitation | Writer ownership is transaction-scoped and the live reader lock budget is 300 ms. Long exclusive locks can still yield `503` without an ETag. Slow storage and kernel I/O remain outside that lock-wait bound. |
| REL-1 | Accepted limitation | Durable admission and warehouse delivery have distinct signals. Delivery metrics include retry, backlog, capacity and quarantine. Legacy pending batches can have unknown age, and a busy or unavailable spool can make a scrape fail. |
| REL-2 | Accepted limitation | The durable ownership journal and guarded cleanup cover interrupted operations with provable ownership. Ambiguous or legacy resources require manual inventory. Cleanup is operator-controlled and ordinary deletion does not sanitize media. |
| SEC-2, original operator finding | Separate future engineering task for broader deployments | SEC-3 supplies individual identities, revocable sessions and shared restart-safe throttling. A highly available authority and phishing-resistant authentication are outside the qualified single-authority deployment. |
| CODE-1 | Accepted limitation | Live reads, reconciliation and checkpoint validation share transaction-scoped runtime-format handling. Live tolerance for a missing legacy `runs` bucket is intentional. Recovery paths retain stricter policies. Structural failure discards partial evidence. |

The deployment boundary remains single-node authoritative storage with investigation-only restore. Cross-store reads are fresh but cannot provide a common bbolt/ClickHouse transaction. The 8 MiB and 20,000-record limits and the accepted PERF-GATE-01 policy apply. This review introduces no production execution-path changes.
