# PERF-GATE-04 Stage 1 benchmark inventory

Inventory version `1` freezes the 60 exact CODE-1 metric identifiers. The existing `code1-v2-three-campaigns` policy still applies. The candidate ceiling is inclusive at 110% of the baseline, with the existing zero-baseline rule and separate contention limits of 99% minimum availability and read p95 strictly below 75 ms. This inventory performs input and output validation only.

The immutable comparison inputs are SEC-3 `5033c6f3066d959596cbc702d62ed6feb90b372e` and production-readiness `e2ed18a7f07036e0ca1832d9b27b0126138d523a`. The archived accepted verdict at `4780aee443fdd41e7e1f93c01c7d21d9d7949bf7` and the later failed verdict retain their original inputs. The inventory overlays the approved timer correction from `7bd5ecc2550b6292fa159fe5b8dbb7ba4e850fd8` on both exact revisions for new measurements.

## All required metric identities

Each row lists the exact benchmark name and its exact units. The manifest uses `benchmark|unit` as the metric identifier. Layer A metrics measure allocations with `ReportAllocs` and `-test.benchmem` through the same timed workload used for Layer B. The operation count is per benchmark sample.

| Exact benchmark | Dataset | Operations | Layer A units | Layer B units |
| --- | --- | ---: | --- | --- |
| `BenchmarkCode1/10/list` | 10 runtime records | 400 | `B/op`, `allocs/op` | `ns/op`, `p50-ns`, `p95-ns`, `p99-ns` |
| `BenchmarkCode1/10/detail` | 10 runtime records | 400 | `B/op`, `allocs/op` | `ns/op`, `p50-ns`, `p95-ns`, `p99-ns` |
| `BenchmarkCode1/10/conditional` | 10 runtime records | 400 | `B/op`, `allocs/op` | `ns/op`, `p50-ns`, `p95-ns`, `p99-ns` |
| `BenchmarkCode1/10/checkpoint-validation` | 10 runtime records | 400 | `B/op`, `allocs/op` | `ns/op` |
| `BenchmarkCode1/20000/list` | 20,000 runtime records | 200 | `B/op`, `allocs/op` | `ns/op`, `p50-ns`, `p95-ns`, `p99-ns` |
| `BenchmarkCode1/20000/detail` | 20,000 runtime records | 200 | `B/op`, `allocs/op` | `ns/op`, `p50-ns`, `p95-ns`, `p99-ns` |
| `BenchmarkCode1/20000/conditional` | 20,000 runtime records | 200 | `B/op`, `allocs/op` | `ns/op`, `p50-ns`, `p95-ns`, `p99-ns` |
| `BenchmarkCode1/20000/checkpoint-validation` | 20,000 runtime records | 200 | `B/op`, `allocs/op` | `ns/op` |
| `BenchmarkIncidentRuntimeAndStore/durable_synthetic_run` | 20 records per incident, 11 commits, 200 distinct incidents | 200 | `B/op`, `allocs/op` | `ns/op` |
| `BenchmarkIncidentRuntimeAndStore/bbolt_read_open_and_copy` | One completed incident, 20 records | 200 | `B/op`, `allocs/op` | `ns/op` |
| `BenchmarkReconciliation/first-verification` | 18 runtime records, committed, no terminal or verification | 200 | `B/op`, `allocs/op` | `ns/op` |
| `BenchmarkReconciliation/already-verified` | 20 runtime records, completed and verified | 200 | `B/op`, `allocs/op` | `ns/op` |
| `BenchmarkReconciliation/unknown` | 19 runtime records, denied terminal, no verification | 200 | `B/op`, `allocs/op` | `ns/op` |
| `BenchmarkReconciliation/near-record-limit` | 19,999 runtime records, committed, no terminal or verification | 200 | `B/op`, `allocs/op` | `ns/op` |
| **Total** | **14 cases** | | **28** | **32** |

The [machine-readable manifest](deploy/code1_benchmark_inventory.json) records each fixture path and identity, exact revisions, dataset, setup, timing scope and teardown. Checkpoint validation retains its original deferred read-handle close in scope. The durable synthetic fixture ends timing before explicit close and still includes the terminal commit. The reconciliation fixtures share the same setup and reset helpers with the equivalence test. Both successful verification cases time a synchronous commit and untimed reset. The other two cases commit zero transactions.

## Reproduce the input check

```text
python -B deploy/benchmark_inventory.py
python -B -m unittest discover -s deploy -p test_benchmark_inventory.py
python -B deploy/benchmark_inventory.py --verify-inputs <new-output-directory>
```

The comparison runner extracts the two exact revisions, stages the same four overlay files, and validates both staged trees against the reviewed fixture hashes. The native fixture helpers and Go dependency files must match after Git LF normalization. Both builds run the timer and reconciliation probes plus all 60 metrics at their frozen operation counts. `equivalence.json` records source and executable hashes, operation-independent evidence digests, transaction counts, and one standalone reset timing per successful case and revision. The probe fixes the verification timestamp for exact evidence comparison. The actual benchmark still uses `time.Now`. Reset timing is a diagnostic sample outside the 60-metric inventory. These runs exercise input parity and produce no performance verdict.

The validator compares the case and unit sets with the accepted evaluator's declarations and locks the canonical manifest digest to its inventory version. Future changes require a deliberately reviewed version and lock entry. Executable hashes need not match between revisions because the implementation being compared is different. Fixture hashes and the persisted reconciliation evidence are required to match.
