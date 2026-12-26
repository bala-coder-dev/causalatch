# Phase 9 REL-1 · Durable delivery observability

The original finding is in [the final backend audit](PHASE9_FINAL_BACKEND_AUDIT.md#6-reliability-findings). The REL-1 comparison baseline is `98152e30daf1fb0562f50a7613aaffa469352a60`, the report-only successor of qualified backend `24f74b39d7c2af0893f89d4aebcb10af312c9e08`.

## Baseline and design

A disposable baseline test bound a real bbolt spool to a controlled ClickHouse HTTP fixture. During an outage its `/healthz` returned `204` with one pending span. After a confirmed insert, `/healthz` still returned `204` and the retained count dropped to zero. After a permanent payload rejection, `/healthz` remained `204` with one retained span. All three scrapes reported `stored_total=0`, `rejected_total=0`, and `ingestion_failures_total=0`. The admission and delivery paths were functioning as designed, but the existing metrics could not distinguish them.

Collector Contrib `0.144.0` still forwards synchronously. Normalizer startup still requires a positive ClickHouse destination verification before starting ingestion or serving metrics. A running normalizer can buffer through an outage. `/healthz` retains its admission-path meaning and the Compose dependency continues using it. ClickHouse `25.8.15.35` delivery still requires the pinned identity check, an insert response with no exception and a matching written row count, and a successful synced bbolt dequeue. The normalizer delivers the same bytes on retry. Quarantine still retains filtered evidence, and quarantine blocks neither future delivery attempts for other batches nor independent bbolt mutation proof.

The existing `/metrics` route uses one read-only bbolt metadata transaction at a time. It does not scan the ledger or payloads, contact ClickHouse, start a second listener, or publish a new host port. An unavailable or busy scrape returns `503`. A fixed set of metric names and labels exposes aggregate counts only. File paths, destinations, credentials, payloads, and identities do not appear in new metrics or structured recovery logs.

Pending admission times and quarantine totals live in optional bbolt observation metadata. Writes and removals share the existing synced transactions. The filtered batch bytes, identity digests, destination binding, and evidence caps remain unchanged. Original spools can open without this metadata. The existing strict startup validation counts quarantine from the retained rows, checks stored observation totals when present, and validates recorded admission times against the current pending queue. The oldest legacy batch without a timestamp reports unknown age, including after restart. A clock behind the stored timestamp also reports unknown age. Do not run an older writer on a spool containing new observation metadata, because older versions do not maintain it.

## Operator signals

In the durable Compose profile an operator can use `docker compose -f compose.durable.yaml exec -T normalizer wget -q -O - http://127.0.0.1:8080/metrics`. Use the existing private network for an approved scraper. Collector health is separate from this scrape.

| Signal | Semantics and initial threshold |
| --- | --- |
| Admission | `causalatch_spans_admitted_total` counts new identities committed to the spool in this process. `causalatch_spans_duplicate_total` counts accepted normalized rows already present in its ledger. `causalatch_spool_admission_headroom=0` flags a measured hard limit or destination mismatch. Exact retries may still succeed at capacity. Alert immediately on mismatch or repeated `causalatch_spool_admission_failures_total` increases. |
| Capacity | Compare identities, retained spans and bytes (pending plus quarantine), and bbolt high-water bytes to their respective configured limits. Start with a warning at 80% sustained for five minutes and escalate hard-limit rejections. Independently monitor mount free space and filesystem quotas. A configured limit gauge does not predict `EDQUOT` or `ENOSPC`. |
| Backlog | Pending spans and bytes exclude quarantine. Alert when `oldest_pending_known=1` and `oldest_pending_seconds>60` for two scrapes 15 seconds apart. A nonzero pending queue with unknown age requires investigating queue persistence or clock skew. The zero age value has meaning only when the known gauge is set. |
| Quarantine | Current batch, span and byte gauges survive restart. Alert on any nonzero quarantine gauge and on increases in the quarantined-span counter. There is no automatic quarantine retry or deletion. |
| Delivery and recovery | `causalatch_spans_stored_total` advances after confirmed insert **and** synced local dequeue. Retry labels distinguish destination, mismatch, uncertain acknowledgement, and local spool failure. `delivery_state` is the last observed worker result. `delivery_last_activity_timestamp_seconds` allows a stalled or unobserved worker to be detected. Alert when observations have been absent for 30 seconds or delivery remains degraded for two scrapes. Recovery records a healthy worker observation after a failure. A successful identity probe can recover the worker state without delivering a span. Use `delivery_last_confirmed_timestamp_seconds` and the stored counter for delivery progress. |
| Process restart | Counters and activity timestamps are per process. A crash can lose a counter increment after a successful commit. The queue gauges come from durable state. During unverified restart the scrape target is unavailable, and sanitized startup logs distinguish retrying verification from definitive startup failure. Alert on a missing target separately. |

## Acceptance and reproduction

- Fault tests require an outage and ambiguous insert to retain the pending batch and record zero delivered spans. Only a confirmed response plus dequeue may advance stored spans. A verified response with a failed local dequeue records a local failure and earns no further delivery credit.
- Verify retry and recovery signals, duplicate admission without incrementing new identities, hard-cap rejection, mismatch and original destination recovery, quarantine separation, and durable gauges and timestamp provenance across restart. Require old spool metadata to report pending age as unknown.
- The pinned Compose outage test checks three retained spans and zero stored while ClickHouse is down, three confirmed spans after original destination recovery, and separate mismatch and headroom signals after replacement. It still runs the HTTP and gRPC crash and retry checks.
- Record before and after metrics by scenario, run formatting, Go unit and race checks, vet, module verification and both complete Phase 9 CI workflows. Compare scrape overhead with empty and 1,000-batch spools using `go test -run '^$' -bench '^BenchmarkDurableMetricsScrape$' -benchmem ./internal/telemetry`.

## Measured results

The remediation candidate is `b097150311ec9d745444adbfeee1a8e37487a087`. The same in-process HTTP scrape benchmark ran against a disposable copy of the baseline and the candidate with Windows/amd64, Go 1.27.5, an Intel i5-12450H, `-benchtime=250ms`, and three trials. The table shows median benchmark averages. It excludes network and scrape interval time and does not establish tail latency under production load.

| Pending batches | Baseline | Candidate |
| --- | ---: | ---: |
| 0 | 1.50 µs, 1,056 B allocated | 14.51 µs, 11,665 B allocated |
| 1,000 | 1.48 µs, 1,056 B allocated | 17.23 µs, 12,082 B allocated |

| Controlled fault | Baseline observation | Candidate observation |
| --- | --- | --- |
| Downstream unavailable | Admission health `204`, no backlog or retry signal | Admission health `204`, one pending span and one destination retry, zero stored |
| Ambiguous insert response | No dedicated signal | One uncertain-ack retry, pending span retained, zero stored |
| Confirmed insert and committed dequeue | `stored_total=0` despite delivered evidence | `stored_total=1`, pending zero, one recovery |
| Permanent payload rejection | Retained count only in bbolt | One quarantined span and 339 quarantined bytes in the fixture, no added delivery credit |
| Restart with pending and quarantined work | No phase-specific gauges or age | Pending and quarantine gauges preserved, recorded age at least 60 s, process delivery counter reset |

The fixture also rejected new identities at the hard identity cap, preserved exact duplicate admission, and kept admission blocked on positively observed destination mismatch. A pre-observability spool accurately reported pending and quarantined spans while reporting the age of its oldest legacy batch as unknown.

Formatting, local Go unit tests, vet and module verification passed. CI passed `go test -race -count=1 ./...`, both Compose profiles, durable crash and quota checks, healthy and mismatched checkpoints, and deployed investigation regression tests. The real durable Compose outage exposed three pending spans and zero delivery credit. It exposed three confirmed spans and zero pending after recovery, then a mismatch and no admission headroom when tested against a replacement. The inherited qualification runner compared `887c134967ffb3c1b349b9812a13cbef6323aa50` with the exact candidate. Phase 5 at 10K spans, Phase 7 at 20K spans, and Phase 8 restart during reads each passed all three pairs, for 18 successful workload runs. [Telemetry CI](https://github.com/bala-coder-dev/causalatch/actions/runs/51932949131) · [Console CI](https://github.com/bala-coder-dev/causalatch/actions/runs/51932948833) · [Durable job](https://github.com/bala-coder-dev/causalatch/actions/runs/51932948833/job/160565902226) · [Checkpoint evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51932948833/artifacts/17906800193) · [Full-scale trial evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51932948833/artifacts/17905399421)
