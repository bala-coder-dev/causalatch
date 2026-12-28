# PERF-GATE-04 Stage 2 shadow statistical evaluator

This standalone experiment reads the immutable [Stage 1 inventory](deploy/code1_benchmark_inventory.json). It uses SEC-3 as A and the inventory's pinned production-readiness candidate as B. The collector, parser, and statistics code have no dependency on the legacy evaluator. The shadow report always declares `production_qualification: false`. An exit status of zero from `evaluate` means the evidence was complete and the report was written, regardless of the metric classifications.

## Reproduce

```text
python -B deploy/perf_shadow.py plan --seed 20260404 --window-seconds 300 --out <new-plan.json>
python -B deploy/perf_shadow.py collect --plan <new-plan.json> --out <new-evidence-directory>
python -B deploy/perf_shadow.py evaluate --input <evidence-directory> --out <new-report.json> --markdown <new-report.md>
python -B deploy/perf_shadow.py evaluate-history --archive data/perf-gate-01/bench-final.zip --out <new-history.json> --markdown <new-history.md>
python -B -m unittest discover -s deploy -p 'test_*.py'
```

Review and retain the plan before collection. The seed determines, by SHA-256, the warm-up order and which measured pair goes first in each window. Each of the 24 windows starts with one warm-up pair, followed by exactly one AB and one BA pair. Windows are nonoverlapping and their starts are separated by at least the declared spacing. The default 300-second spacing makes a complete real collection a multi-hour run. The 48 measured pairs and 24 warm-up pairs generate 288 fresh benchmark processes, since each revision executes the existing small and large groups separately. Warm-up still exercises the same Go operations and emits auditable logs. Its observations are excluded from all statistics.

The collector builds both pinned revisions before the first window, with the same Go toolchain, frozen fixture bytes, and `GOMAXPROCS=2`. It uses a new temporary fixture directory for every process. The measured groups retain the exact 60 benchmark and unit identities and 400/200 operation counts. The executable digest is checked before each window. Measurement logs, process times and exits, fixture and executable digests, and the executed schedule are retained. The collector stops on invalid output after saving its raw log and receipt. The evaluator validates the complete schedule, spacing, receipts, raw hashes, benchmark names, all required units, and the operation counts. Missing, duplicated, malformed, failed, or out-of-order evidence produces a nonzero exit. Plans, collections, and evaluations require fresh output paths.

## Statistics and limits

The primary point comparison is `median(B) / median(A)`. The decision statistic is the exact contrast `median(B) − 1.10 × median(A)`, which also works with a zero baseline. The report keeps all 48 observations, their exact values, absolute and percentage pair deltas, per-label medians, median absolute deviation (MAD) and range, and separate AB/BA delta summaries. An individual pair is above the ceiling when `B > 1.10 × A`. A pair is an outlier when its signed delta is more than three MAD from the median delta. When MAD is zero, any deviation is flagged. All flagged observations stay in the estimates.

The report method `window-percentile-bootstrap-v2` uses nominal 95% two-sided percentile intervals from 10,000 deterministic draws. A Python PRNG seeded from the recorded plan seed selects 24 complete time windows with replacement per draw. Both opposite-order pairs remain together, and the same draws are used across metrics. Nearest ranks select the 2.5th and 97.5th percentiles of the resampled ratio of medians, the median of paired differences, and the ceiling contrast. The paired-difference interval measures uncertainty around a zero change. The contrast interval addresses the practical ceiling. If its upper bound is at or below zero, the shadow label is `within_ceiling`. If its lower bound is strictly above zero, the label is `above_ceiling`. Otherwise it is `inconclusive`. Exact scaled arithmetic handles the inclusive boundary. Point estimates and above-ceiling observations remain visible in every case. A zero denominator yields a null ratio or percentage, and an undefined ratio in any resample yields a null ratio interval. The contrast remains available.

The three fixed consecutive eight-window blocks report paired dispersion, ratios and ceiling contrasts, including whether their point comparisons disagree. They are sensitivity diagnostics. The full 24-window interval controls the shadow classification. A/B order effects remain visible as another diagnostic. Between-window serial dependence can make nominal intervals too narrow. The intervals are per metric and have no simultaneous 95% coverage across the 60 metrics. High-variance or asymmetric runner effects, interval coverage, and sensitivity near +10% require real-runner calibration. A complete controlled real Linux campaign remains outstanding.

The evaluator supports one predeclared 48-pair look. It retains plan, build and receipt SHA-256 hashes. Verified receipts identify every raw log by SHA-256. JSON is written first using an exclusive output path. Markdown is rendered from that saved JSON and also requires a fresh path. Repeated evaluation with identical inputs and Python 3.12 produces identical bytes. Reports never control release decisions.

## Historical replay

`evaluate-history` verifies the preserved ZIP SHA-256 and all 98 entry identities, then reparses the 60 raw measurement logs using the frozen metric names and operation counts. The replay compares all 180 raw-derived campaign results and all 60 historical decisions with the archived verdict. It retains all 15 matched pairs per metric and all five campaign excursions. The 30 archived trial receipts are required. Build, memory, contention and other supporting entries are retained and hashed as provenance. The historical statistical replay does not reevaluate contention.

The archive compares SEC-3 against `4780aee443fdd41e7e1f93c01c7d21d9d7949bf7`. The frozen Stage 1 candidate is `e2ed18a7f07036e0ca1832d9b27b0126138d523a`. The complete fixture comparison is in the JSON. The durable and reconciliation fixture hashes differ. The historical schedule used three campaigns of five pairs with order reconstructed from the legacy schedule, without the controlled time-window and warm-up structure. Historical receipts do not establish executable identities or per-process times. These observations remain separate from controlled measurements and receive no controlled classification.

## Qualification evidence

- The controlled A/A fixture processed 48 measured pairs and 24 warm-up pairs with 10,000 bootstrap draws. All 60 metrics were within the ceiling. Regression tests exercised the inclusive boundary, clear regression, high dispersion, asymmetric outliers, zero baselines, incomplete or invalid input, opposing AB/BA effects, and inconsistent time blocks.
- Historical replay matched all 60 archived metric decisions and all 180 campaign comparisons. The five over-ceiling campaign results remain present, along with the raw values for every individual pair.
- Repeated JSON and Markdown reports were byte-identical. The same artifacts also matched between Windows Python 3.12.10 and Linux Python 3.12.16.
- The full Python regression suite passed 59 tests on Linux. Windows passed 52 tests with seven Linux-only checkpoint tests skipped.
- Go 1.27.5 passed unit tests, vet, and module verification on Linux and Windows. The complete Go race suite passed on Linux.

The local qualification bundle is in `data/perf-gate-04-stage2-extension-20261228T071209Z`. It contains the controlled synthetic reports, historical reports, regression logs, and cross-platform hash comparisons. The input archives remain read-only and the evidence bundle is separate from the preserved artifacts.
