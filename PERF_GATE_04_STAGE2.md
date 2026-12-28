# PERF-GATE-04 Stage 2 shadow statistical evaluator

This standalone experiment reads the immutable [Stage 1 inventory](deploy/code1_benchmark_inventory.json). It uses SEC-3 as A and the inventory's pinned production-readiness candidate as B. The collector, parser, and statistics code have no dependency on the legacy evaluator. The shadow report always declares `production_qualification: false`. An exit status of zero from `evaluate` means the evidence was complete and the report was written, regardless of the metric classifications.

## Reproduce

```text
python -B deploy/perf_shadow.py plan --seed 20260404 --window-seconds 300 --out <new-plan.json>
python -B deploy/perf_shadow.py collect --plan <new-plan.json> --out <new-evidence-directory>
python -B deploy/perf_shadow.py evaluate --input <evidence-directory> --out <new-report.json>
python -B -m unittest discover -s deploy -p 'test_*.py'
```

Review and retain the plan before collection. The seed determines, by SHA-256, the warm-up order and which measured pair goes first in each window. Each of the 24 windows starts with one warm-up pair, followed by exactly one AB and one BA pair. Windows are nonoverlapping and their starts are separated by at least the declared spacing. The default 300-second spacing makes a complete real collection a multi-hour run. The 48 measured pairs and 24 warm-up pairs generate 288 fresh benchmark processes, since each revision executes the existing small and large groups separately. Warm-up still exercises the same Go operations and emits auditable logs. Its observations are excluded from all statistics.

The collector builds both pinned revisions before the first window, with the same Go toolchain, frozen fixture bytes, and `GOMAXPROCS=2`. It uses a new temporary fixture directory for every process. The measured groups retain the exact 60 benchmark and unit identities and 400/200 operation counts. The executable digest is checked before each window. Measurement logs, process times and exits, fixture and executable digests, and the executed schedule are retained. The collector stops on invalid output after saving its raw log and receipt. The evaluator validates the complete schedule, spacing, receipts, raw hashes, benchmark names, all required units, and the operation counts. Missing, duplicated, malformed, failed, or out-of-order evidence produces a nonzero exit. Plans, collections, and evaluations require fresh output paths.

## Statistics and limits

The primary point comparison is `median(B) / median(A)`. The decision statistic is the exact contrast `median(B) − 1.10 × median(A)`, which also works with a zero baseline. For each metric, the report includes all 48 absolute and percentage pair deltas, per-label medians, median absolute deviation and range, and separate AB/BA delta summaries. A pair whose absolute delta lies more than three median absolute deviations from the median is flagged. When MAD is zero, any deviation is flagged. The flagged observations remain in all estimates.

The confidence intervals are nominal 95% two-sided percentile intervals from 10,000 seeded bootstrap draws. Each draw resamples complete time windows, keeping both opposite-order pairs together and using the same draws for every metric. The reported contrast uses exact scaled integers for the ceiling decision. If the contrast upper bound is at or below zero, the shadow label is `within_ceiling`. If its lower bound is strictly above zero, the label is `above_ceiling`. Otherwise the label is `inconclusive`. For a zero denominator, a percentage or ratio is null and the contrast remains available.

These intervals are per-metric exploratory results. Coverage, serial dependence between windows, simultaneous decisions, and sensitivity near +10% require real-runner calibration. A/B order effects remain visible and do not change the threshold. The implementation supports a single predeclared 48-pair look. No automatic continuation, outlier deletion, release gate, or runner provisioning is included. A real collector run uses installed Linux or Windows tooling and records the target. Only the Stage 1 workloads are exercised, and no release verdict is inferred from a shadow run.
