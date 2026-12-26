"""Compare CODE-1 with accepted SEC-3 using the same benchmark sources."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import statistics
import subprocess
import tempfile
import zipfile


BASELINE = "5033c6f3066d959596cbc702d62ed6feb90b372e"
ROOT = Path(__file__).resolve().parent.parent
FIXTURES = ("code1_benchmark_test.go", "phase5_benchmark_test.go", "reconciliation_benchmark_test.go")
BENCHMARK = "^Benchmark(Code1|IncidentRuntimeAndStore|Reconciliation)$"
SMALL_RUN = "^BenchmarkCode1$/^10$"


def command(args, cwd, env, output, timeout=240):
    with output.open("w", encoding="utf-8") as handle:
        try:
            return subprocess.run(args, cwd=cwd, env=env, stdout=handle,
                                  stderr=subprocess.STDOUT, timeout=timeout).returncode
        except subprocess.TimeoutExpired:
            handle.write(f"command timed out after {timeout}s\n")
            return 124


def benchmark_metrics(log):
    measurements = {}
    for line in log.read_text(encoding="utf-8").splitlines():
        if line.startswith("Benchmark"):
            row = line.split()
            name = re.sub(r"-\d+$", "", row[0])
            measurements[name] = {row[i + 1]: float(row[i]) for i in range(2, len(row), 2)}
    return measurements


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=False)
    candidate = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    subprocess.run(["git", "merge-base", "--is-ancestor", BASELINE, candidate], cwd=ROOT, check=True)
    env = dict(os.environ, GOMAXPROCS="2", GOWORK="off")
    artifacts = {
        "baseline": BASELINE, "candidate": candidate, "platform": platform.platform(),
        "go": subprocess.check_output(["go", "version"], text=True).strip(),
        "gomaxprocs": 2, "iterations_per_sample": {"small_runtime": 400, "other_cases": 40},
        "fixture_sha256": {name: hashlib.sha256((ROOT / name).read_bytes()).hexdigest() for name in FIXTURES},
        "trials": [],
    }
    report = out / "results.json"
    binaries = {}
    with tempfile.TemporaryDirectory(prefix="causalatch-code1-") as temporary:
        folder = Path(temporary)
        for label, revision in (("baseline", BASELINE), ("candidate", candidate)):
            tree, archive = folder / label, folder / f"{label}.zip"
            subprocess.run(["git", "archive", "--format=zip", "--output", str(archive), revision],
                           cwd=ROOT, check=True)
            with zipfile.ZipFile(archive) as source:
                source.extractall(tree)
            for name in FIXTURES:
                shutil.copyfile(ROOT / name, tree / name)
            suffix = ".exe" if os.name == "nt" else ""
            tests, cli = folder / f"{label}-test{suffix}", folder / f"{label}-cli{suffix}"
            binaries[label] = (tree, tests, cli)
            for kind, args in (("test", ["go", "test", "-c", "-o", str(tests), "."]),
                               ("cli", ["go", "build", "-o", str(cli), "."])):
                log = out / f"{label}-{kind}-build.log"
                if command(args, tree, env, log) != 0:
                    raise SystemExit(f"build failed, see {log}")

        for pair in range(1, 6):
            order = ("baseline", "candidate") if pair % 2 else ("candidate", "baseline")
            for label in order:
                tree, tests, _ = binaries[label]
                log = out / f"pair-{pair}-{label}.log"
                small_log = out / f"pair-{pair}-{label}-small.log"
                memory = out / f"pair-{pair}-{label}-memory.txt"
                args = [str(tests), "-test.run=^$", f"-test.bench={BENCHMARK}",
                        f"-test.skip={SMALL_RUN}", "-test.benchmem", "-test.benchtime=40x"]
                if platform.system() == "Linux" and Path("/usr/bin/time").exists():
                    args = ["/usr/bin/time", "-v", "-o", str(memory), *args]
                code = command(args, tree, env, log)
                small_code = command([str(tests), "-test.run=^$", f"-test.bench={SMALL_RUN}",
                                      "-test.benchmem", "-test.benchtime=400x"], tree, env, small_log)
                large, small = benchmark_metrics(log), benchmark_metrics(small_log)
                metrics = {**large, **small}
                ok = code == small_code == 0 and len(large) == 10 and len(small) == 4 and len(metrics) == 14
                print(f"CODE-1 pair {pair} {label}: {'PASS' if ok else 'FAIL'}", flush=True)
                artifacts["trials"].append({"pair": pair, "revision": label, "pass": ok,
                                            "exit": code, "raw": log.name, "small_exit": small_code,
                                            "small_raw": small_log.name, "benchmarks": metrics})
                report.write_text(json.dumps(artifacts, indent=2), encoding="utf-8")

        contention = out / "contention.jsonl"
        status = command(
            [os.sys.executable, "deploy/qualify_runtime_contention.py", "--trials", "5",
             "--baseline", str(binaries["baseline"][2]), "--binary", str(binaries["candidate"][2])],
            ROOT, env, contention,
        )

    rows = []
    for line in contention.read_text(encoding="utf-8").splitlines():
        try:
            rows.append(json.loads(line))
        except json.JSONDecodeError:
            continue
    target = status == 0 and len(rows) == 20 and all(
        row["availability_pct"] >= 99 and row["reads"]["p95_ms"] < 75
        for row in rows if row["revision"] == "candidate"
    )
    artifacts["contention_pass"] = target
    report.write_text(json.dumps(artifacts, indent=2), encoding="utf-8")

    series = {}
    for trial in artifacts["trials"]:
        for name, metrics in trial["benchmarks"].items():
            for unit, value in metrics.items():
                series.setdefault((name, unit, trial["revision"]), []).append(value)
    lines = ["| Case | Metric | Baseline median | Candidate median | Change |",
             "| --- | --- | ---: | ---: | ---: |"]
    for name, unit in sorted({(name, unit) for name, unit, _ in series}):
        before, after = (series.get((name, unit, label), []) for label in ("baseline", "candidate"))
        if len(before) == len(after) == 5:
            base, cand = statistics.median(before), statistics.median(after)
            change = f"{100 * (cand / base - 1):+.2f}%" if base else "n/a"
            lines.append(f"| {name} | {unit} | {base:g} | {cand:g} | {change} |")
    (out / "benchmark-summary.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    print(f"PERF-1 contention: {'PASS' if target else 'FAIL'} ({len(rows)} executions)", flush=True)
    return 0 if target and all(trial["pass"] for trial in artifacts["trials"]) else 1


if __name__ == "__main__":
    raise SystemExit(main())
