"""Collect and gate CODE-1 performance against the accepted SEC-3 baseline."""
import argparse
from decimal import Decimal
from fractions import Fraction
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
CAMPAIGNS = (1, 2, 3)
PAIRS = (1, 2, 3, 4, 5)
SIDES = ("baseline", "candidate")
CEILING = Fraction(11, 10)
POLICY = "code1-v2-three-campaigns"
STANDARD = {"ns/op", "B/op", "allocs/op"}
PERCENTILES = {"p50-ns", "p95-ns", "p99-ns"}
SMALL_CASES = {
    f"BenchmarkCode1/10/{name}": STANDARD | PERCENTILES
    for name in ("list", "detail", "conditional")
}
SMALL_CASES["BenchmarkCode1/10/checkpoint-validation"] = STANDARD
LARGE_CASES = {
    **{name.replace("/10/", "/20000/"): units for name, units in SMALL_CASES.items()},
    **{f"BenchmarkIncidentRuntimeAndStore/{name}": STANDARD
       for name in ("durable_synthetic_run", "bbolt_read_open_and_copy")},
    **{f"BenchmarkReconciliation/{name}": STANDARD
       for name in ("first-verification", "already-verified", "unknown", "near-record-limit")},
}
SMALL_ITERATIONS = 400
LARGE_ITERATIONS = 200
NUMBER = re.compile(r"\d{1,24}(?:\.\d{1,15})?(?:[eE][+-]?\d{1,2})?\Z")
EXPECTED = {(c, p, s) for c in CAMPAIGNS for p in PAIRS for s in SIDES}


def command(args, cwd, env, output, timeout=240):
    with output.open("w", encoding="utf-8") as handle:
        try:
            return subprocess.run(args, cwd=cwd, env=env, stdout=handle,
                                  stderr=subprocess.STDOUT, timeout=timeout).returncode
        except subprocess.TimeoutExpired:
            handle.write(f"command timed out after {timeout}s\n")
            return 124
        except OSError as err:
            handle.write(f"command could not start: {err}\n")
            return 1


def raw_paths(out, campaign, pair, side):
    prefix = f"campaign-{campaign}-pair-{pair}-{side}"
    return out / f"{prefix}.log", out / f"{prefix}-small.log", out / f"{prefix}-memory.txt"


def benchmark_metrics(log, expected, iterations):
    measured = {}
    passed = False
    for line in log.read_text(encoding="utf-8").splitlines():
        if line == "PASS":
            passed = True
        if not line.startswith("Benchmark"):
            continue
        row = line.split()
        name = row[0].removesuffix("-2")
        if (name not in expected or name in measured or not row[0].endswith("-2")
                or len(row) != 2 + 2 * len(expected[name]) or row[1] != str(iterations)):
            raise ValueError(f"{log.name}: unexpected, malformed or repeated benchmark row: {line}")
        values = {}
        for raw, unit in zip(row[2::2], row[3::2]):
            if unit not in expected[name] or unit in values or not NUMBER.fullmatch(raw):
                raise ValueError(f"{log.name}: invalid benchmark measurement: {line}")
            value = Decimal(raw)
            if unit not in ("B/op", "allocs/op") and value <= 0:
                raise ValueError(f"{log.name}: timing must be positive: {line}")
            values[unit] = value
        measured[name] = values
    if set(measured) != set(expected) or not passed:
        raise ValueError(f"{log.name}: incomplete benchmark output")
    return measured


def collect(out):
    out.mkdir(parents=True, exist_ok=False)
    candidate = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    subprocess.run(["git", "merge-base", "--is-ancestor", BASELINE, candidate], cwd=ROOT, check=True)
    env = dict(os.environ, GOMAXPROCS="2", GOWORK="off")
    artifacts = {
        "policy": POLICY, "baseline": BASELINE, "candidate": candidate, "platform": platform.platform(),
        "go": subprocess.check_output(["go", "version"], text=True).strip(),
        "gomaxprocs": 2, "iterations_per_sample": {"small_runtime": SMALL_ITERATIONS, "other_cases": LARGE_ITERATIONS},
        "fixture_sha256": {name: hashlib.sha256((ROOT / name).read_bytes()).hexdigest() for name in FIXTURES},
        "trials": [],
    }
    report = out / "collection.json"
    report.write_text(json.dumps(artifacts, indent=2), encoding="utf-8")
    binaries = {}
    with tempfile.TemporaryDirectory(prefix="causalatch-code1-") as temporary:
        folder = Path(temporary)
        for label, revision in zip(SIDES, (BASELINE, candidate)):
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
            for kind, argv in (("test", ["go", "test", "-c", "-o", str(tests), "."]),
                               ("cli", ["go", "build", "-o", str(cli), "."])):
                log = out / f"{label}-{kind}-build.log"
                if command(argv, tree, env, log) != 0:
                    raise SystemExit(f"build failed, see {log}")

        for campaign in CAMPAIGNS:
            for pair in PAIRS:
                order = SIDES if (campaign + pair) % 2 == 0 else SIDES[::-1]
                for side in order:
                    tree, tests, _ = binaries[side]
                    log, small_log, memory = raw_paths(out, campaign, pair, side)
                    args = [str(tests), "-test.run=^$", f"-test.bench={BENCHMARK}",
                            f"-test.skip={SMALL_RUN}", "-test.benchmem", f"-test.benchtime={LARGE_ITERATIONS}x"]
                    if platform.system() == "Linux" and Path("/usr/bin/time").exists():
                        args = ["/usr/bin/time", "-v", "-o", str(memory), *args]
                    code = command(args, tree, env, log)
                    small_code = command([str(tests), "-test.run=^$", f"-test.bench={SMALL_RUN}",
                                          "-test.benchmem", f"-test.benchtime={SMALL_ITERATIONS}x"], tree, env, small_log)
                    print(f"Campaign {campaign} pair {pair} {side}: functional exits {code}/{small_code}", flush=True)
                    artifacts["trials"].append({"campaign": campaign, "pair": pair, "revision": side,
                                                "exit": code, "small_exit": small_code})
                    report.write_text(json.dumps(artifacts, indent=2), encoding="utf-8")

        artifacts["contention_exit"] = command(
            [os.sys.executable, "deploy/qualify_runtime_contention.py", "--trials", "5",
             "--baseline", str(binaries["baseline"][2]), "--binary", str(binaries["candidate"][2])],
            ROOT, env, out / "contention.jsonl",
        )
    report.write_text(json.dumps(artifacts, indent=2), encoding="utf-8")


def collect_trial_status(report):
    trials = {}
    for trial in report["trials"]:
        key = (trial["campaign"], trial["pair"], trial["revision"])
        if (type(key[0]) is not int or type(key[1]) is not int or key not in EXPECTED or key in trials
                or any(type(trial[k]) is not int for k in ("exit", "small_exit"))):
            raise ValueError(f"invalid or duplicate benchmark trial: {key}")
        trials[key] = trial["exit"] == trial["small_exit"] == 0
    if set(trials) != EXPECTED:
        raise ValueError(f"incomplete paired trials: {sorted(EXPECTED - trials.keys())}")
    return trials


def check_contention(out, report):
    expected = {(p, w, s) for p in PAIRS for w in ("single", "sustained") for s in SIDES}
    seen = set()
    ok = type(report["contention_exit"]) is int and report["contention_exit"] == 0
    for line in (out / "contention.jsonl").read_text(encoding="utf-8").splitlines():
        row = json.loads(line, parse_float=Decimal)
        key = (row["trial"], row["workload"], row["revision"])
        if type(key[0]) is not int or key not in expected or key in seen:
            raise ValueError(f"invalid or duplicate contention result: {key}")
        seen.add(key)
        availability, p95 = row["availability_pct"], row["reads"]["p95_ms"]
        for value, low, high in ((availability, 0, 100), (p95, 0, None)):
            if type(value) not in (int, Decimal) or not Decimal(value).is_finite() or value < low or (
                    high is not None and value > high):
                raise ValueError(f"invalid contention measurement: {key}")
        if key[2] == "candidate":
            ok = ok and availability >= 99 and p95 < 75
    if seen != expected:
        raise ValueError("incomplete contention executions")
    return ok


def compare_campaigns(series):
    rows = []
    for name, units in sorted((SMALL_CASES | LARGE_CASES).items()):
        for unit in sorted(units):
            campaigns = []
            for campaign in CAMPAIGNS:
                before, after = (statistics.median(series[(campaign, name, unit, side)]) for side in SIDES)
                passed = Fraction(after) <= Fraction(before) * CEILING
                change = (after / before - 1) * 100 if before else (Decimal(0) if not after else Decimal("Infinity"))
                campaigns.append({"campaign": campaign, "baseline": str(before), "candidate": str(after),
                                  "change_pct": str(round(change, 4)) if change.is_finite() else "infinite",
                                  "pass": passed})
            rows.append({"case": name, "unit": unit, "campaigns": campaigns,
                         "pass": sum(c["pass"] for c in campaigns) >= 2})
    return rows


def evaluate(out):
    result = {"policy": POLICY, "ceiling_percent": 10, "functional_pass": False,
              "performance_pass": False, "contention_pass": False, "errors": [], "metrics": []}
    try:
        report = json.loads((out / "collection.json").read_text(encoding="utf-8"))
        if (report["policy"] != POLICY or report["baseline"] != BASELINE
                or not re.fullmatch(r"[0-9a-f]{40}", report["candidate"])
                or report["gomaxprocs"] != 2
                or report["iterations_per_sample"] != {"small_runtime": SMALL_ITERATIONS, "other_cases": LARGE_ITERATIONS}
                or set(report["fixture_sha256"]) != set(FIXTURES)
                or any(not re.fullmatch(r"[0-9a-f]{64}", d) for d in report["fixture_sha256"].values())):
            raise ValueError("collection does not match the declared policy, baseline or fixture format")
        result.update(baseline=report["baseline"], candidate=report["candidate"])
    except (OSError, ValueError, KeyError, TypeError) as err:
        result["errors"].append(f"collection: {err}")
        return write_verdict(out, result)

    try:
        result["contention_pass"] = check_contention(out, report)
    except (OSError, ValueError, KeyError, TypeError) as err:
        result["errors"].append(f"contention: {err}")

    try:
        trials = collect_trial_status(report)
        result["functional_pass"] = all(trials.values())
        series = {}
        for campaign, pair, side in sorted(trials):
            large, small, _ = raw_paths(out, campaign, pair, side)
            try:
                values = benchmark_metrics(large, LARGE_CASES, LARGE_ITERATIONS) | benchmark_metrics(
                    small, SMALL_CASES, SMALL_ITERATIONS)
            except (OSError, ValueError) as err:
                result["errors"].append(str(err))
                continue
            for name, metrics in values.items():
                for unit, value in metrics.items():
                    series.setdefault((campaign, name, unit, side), []).append(value)
        if (result["functional_pass"] and series
                and len(series) == len(CAMPAIGNS) * len(SIDES) * sum(map(len, (SMALL_CASES | LARGE_CASES).values()))
                and all(len(samples) == len(PAIRS) for samples in series.values())):
            result["metrics"] = compare_campaigns(series)
            result["performance_pass"] = all(row["pass"] for row in result["metrics"])
    except (OSError, ValueError, KeyError, TypeError) as err:
        result["errors"].append(f"benchmark trials: {err}")
    return write_verdict(out, result)


def write_verdict(out, result):
    (out / "results.json").write_text(json.dumps(result, indent=2), encoding="utf-8")
    lines = [f"Baseline {result.get('baseline', 'unavailable')}", f"Candidate {result.get('candidate', 'unavailable')}", ""]
    for label in ("functional", "performance", "contention"):
        status = f"{label.upper()}: {'PASS' if result[label + '_pass'] else 'FAIL'}"
        print(status, flush=True)
        lines.append(status)
    lines.extend(["", "| Case | Metric | Campaign | Baseline median | Candidate median | Change % | Campaign | Metric gate |",
                  "| --- | --- | ---: | ---: | ---: | ---: | --- | --- |"])
    for metric in result["metrics"]:
        for c in metric["campaigns"]:
            lines.append(f"| {metric['case']} | {metric['unit']} | {c['campaign']} | {c['baseline']} | "
                         f"{c['candidate']} | {c['change_pct']} | {'PASS' if c['pass'] else 'FAIL'} | "
                         f"{'PASS' if metric['pass'] else 'FAIL'} |")
    lines.extend(["", *result["errors"]])
    (out / "benchmark-summary.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--collect-only", action="store_true", help="collect and check functional and contention results")
    mode.add_argument("--evaluate", action="store_true", help="enforce all gates on previously collected raw results")
    args = parser.parse_args()
    out = args.out.resolve()
    if not args.evaluate:
        collect(out)
    result = evaluate(out)
    return 0 if result["functional_pass"] and result["contention_pass"] and (
        args.collect_only or result["performance_pass"]) else 1


if __name__ == "__main__":
    raise SystemExit(main())
