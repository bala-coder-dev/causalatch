# Phase 5 performance and reliability

Baseline `f0d60d0752dccbf4b1514ba8f1bf45024ed7bf43` was the verified Phase 4 console. Profiles were collected on Windows amd64, Intel Core i5-12450H, Go 1.27.5. The timing tables record the performance milestone before the dependency update, with the Collector and ClickHouse pinned by Compose. These are development measurements, with no performance thresholds.

## Audit and measured optimization

The CPU profile showed map work, comparisons, copying and GC scanning. In the 10,000-span allocation profile, graph assembly accounted for almost all allocation space. The direct graph assembly frame accounted for 67.4%, edge insertion for 17.7%, and parent-cycle detection for 11.1%. The old graph stored full nodes in the lookup map, sorted full node values, grew output slices repeatedly, and allocated separate walk state for each parent traversal.

Replay now stores nodes contiguously, indexes compact offsets, sorts indices, and allocates the output at its known size. Parent-cycle detection shares a visitation map across walks. The projection re-sorts edges only when authoritative mutation edges were appended. API shapes and graph identities are preserved. Runtime execution and authoritative mutation decisions use the existing evidence rules. In the matched benchmark profiles, the flat CPU sample share in `runtime.scanObject` fell from 5.04% to 3.12%. This measures the share of observed CPU samples across the suite.

### Matched synthetic benchmarks

Values are medians of three runs with a 500 ms benchmark target. Allocation counts below report decimal megabytes per operation. Projection includes JSON serialization. Database I/O and transport are excluded. Response sizes stayed at 324,218 and 3,262,721 bytes for the 1,000 and 10,000 fixtures.

| Fixture | Before | After | Before allocation | After allocation |
| --- | ---: | ---: | ---: | ---: |
| 1,000 spans, graph | 3.02 ms | 1.62 ms | 2.21 MB | 0.93 MB |
| 1,000 spans, projection and JSON | 5.07 ms | 3.50 ms | 3.71 MB | 1.77 MB |
| 10,000 spans, graph | 29.10 ms | 20.63 ms | 23.32 MB | 8.32 MB |
| 10,000 spans, projection and JSON | 48.17 ms | 38.26 ms | 43.70 MB | 24.49 MB |

The single-iteration 50,000- and 100,000-span projection benchmarks use parent chains without the links in the smaller fixtures. They took 206.91 ms and 640.13 ms, allocated 133.00 MB and 262.66 MB, and produced 14.13 MB and 28.28 MB of JSON. These costs help explain keeping the bounded public read.

Isolated stage measurements were 11.37 ms/op for a durable synthetic runtime with simulated waits, 224.51 µs/op for opening and copying one saved bbolt run, and 171.81 µs/op for normalizing a 128-span batch without serialization or storage. The runtime timing includes durable bbolt writes and excludes intentional tool waits.

## Real Compose and HTTP measurements

An isolated project sent OTLP HTTP batches in reverse span order within each submitted window. Each window waited for ClickHouse visibility before advancing. The table measures the interval from first submission until the full run was visible. Window visibility p95 covers windows up to 4,096 spans and includes up to 50 ms polling granularity. Storage measures the change in total active ClickHouse part bytes on the isolated stack. It can be affected by background merges.

| Spans | Persisted in | Spans/s | Window p95 | Active part delta | Count query |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1,000 | 257 ms | 3,886 | 257 ms | 27,518 B | 6.98 ms |
| 10,000 | 1.07 s | 9,360 | 476 ms | 224,245 B | 9.22 ms |
| 50,000 | 3.28 s | 15,238 | 343 ms | 1,067,557 B | 13.97 ms |
| 100,000 | 6.35 s | 15,737 | 324 ms | 2,118,982 B | 26.84 ms |

The 10,000-span `EXPLAIN indexes=1` plan selected 5 of 8 parts and 9 of 12 granules using the existing `run_lookup` Bloom filter. The measured fixture gives no basis for adding another index.

| Spans | ClickHouse projected read | API p50 | API p95 | API p99 | Timeline request | API body |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1,000 | 15.94 ms | 18.70 ms | 24.15 ms | 38.25 ms | 22.26 ms | 450,215 B |
| 10,000 | 67.50 ms | 116.45 ms | 154.95 ms | 156.10 ms | 83.00 ms | 4,500,215 B |

The API used the real Go handler on a local socket with actual ClickHouse and an empty bbolt store to exercise telemetry-only incidents. It included evidence reads and uncompressed response transfer. Percentiles use 30 sequential samples, and p99 is the largest observation at that sample size. Timeline latency is one separate observation. Both 50,000 and 100,000 spans persisted successfully, and both investigation requests returned `422` at the existing 20,000-row source cap. Eight simultaneous requests returned four successes and four overload responses in each of the two supported sizes.

Five Docker samples recorded peaks of 810 MB and 384% CPU for ClickHouse, 8.36 MB and 49% CPU for the normalizer, and 49.9 MB and 21% CPU for the Collector. Docker reports CPU across cores, and sample peaks can miss short bursts. The Go driver and test HTTP server had a sampled heap peak of 50.1 MB and 1.26 cumulative GC CPU seconds. Heap use differs from process RSS.

## Failure and concurrency verification

The tests cover duplicate and delayed telemetry, reverse submission, missing parent links, deterministic replay, and missing commit evidence remaining unknown. The restart test stops only the isolated ClickHouse service. During the outage the API marks telemetry unavailable and preserves the authoritative verified commit. It returns byte-identical replay once storage recovers. The bbolt lock test checks bounded failure and reads after the writer closes. API and normalizer tests fill all four slots, verify overload responses, cancel active requests, and prove that slots become usable again.

The full browser regression suite still exercises the authenticated 2D SVG console and HTTP polling. Phase 4's final local browser run reported 263/458 ms graph-ready and 80/94 ms timeline switches for 1,000/10,000 synthetic spans. The final Phase 4 Linux CI run reported 114/183 ms graph-ready and 45/49 ms timeline switches for the same payloads. PHASE4.md records an earlier local sample. The Phase 5 local regression measured 300/380 ms graph-ready, 62/91 ms timeline switches, and 3.46/8.21 MB of JavaScript heap after collection at those sizes. These are separate browser environments and runs. Browser fixtures exclude database and network latency, so use the measured live HTTP table for backend latency. [Final Phase 4 CI evidence](https://github.com/bala-coder-dev/causalatch/actions/runs/51009694271)

The dependency audit upgraded Go to 1.27.5, OpenTelemetry to 1.47.0, gRPC to 1.83.2, and Go networking modules to the patched versions selected in `go.mod`. After the update, `govulncheck` reported no vulnerabilities for the scanned Go packages and `npm audit` reported zero for the console dependencies. These checks cover the Go and npm dependency sets. [Go vulnerability database](https://pkg.go.dev/vuln/)

## Reproduce

From the repository root in PowerShell:

```powershell
New-Item -ItemType Directory -Force data/phase5 | Out-Null
go test ./internal/replay -run '^$' -bench '^BenchmarkInvestigation$' -benchmem -count=3 -benchtime=500ms '-cpuprofile=data/phase5/replay.cpu' '-memprofile=data/phase5/replay.mem' '-o=data/phase5/replay.test.exe'
go tool pprof -top data/phase5/replay.test.exe data/phase5/replay.cpu
go tool pprof -top -alloc_space data/phase5/replay.test.exe data/phase5/replay.mem
go test ./internal/replay -run '^$' -bench '^BenchmarkLargeInvestigation$' -benchmem -benchtime=1x
go test . -run '^$' -bench '^BenchmarkIncidentRuntimeAndStore$' -benchmem -benchtime=500ms
go test ./internal/telemetry -run '^$' -bench '^BenchmarkNormalizeBatch$' -benchmem -benchtime=500ms
docker compose -p causalatch-perf -f compose.yaml -f compose.perf.yaml up -d --build --wait
$env:CAUSALATCH_PERF='1'
$env:CAUSALATCH_PERF_STATS='1'
$env:CAUSALATCH_PERF_RESTART='1'
go test -count=1 -v . -run '^TestPhase5(LivePerformance|DatabaseRestart)$'
docker compose -p causalatch-perf -f compose.yaml -f compose.perf.yaml down
```

The default console remains on its own Compose project and ports. The performance project retains its volume after `down`. A fresh disposable volume gives the clearest storage comparison. The CI smoke job runs the race detector and uses the 1,000-span case. Run the entire size sweep locally for repeatable capacity measurements. Use `go test -race ./...` with cgo and the appropriate platform C compiler. [Go race detector requirements](https://go.dev/doc/articles/race_detector)

Repeated API polling still rebuilds the read snapshot to compute its validator, and ClickHouse and bbolt remain independently consistent. The study does not measure remote network delay, sustainable multi-tenant traffic, or process RSS on the Windows driver. The existing resource limits and evidence verification rules remain in force.
