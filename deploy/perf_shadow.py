"""Plan, collect, and evaluate an independent PERF-GATE-04 shadow experiment."""

import argparse
from collections import defaultdict
from fractions import Fraction
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time
import zipfile

from perf_shadow_stats import BOOTSTRAP_DRAWS, CEILING, METHOD_VERSION, analyze_metric, bootstrap_windows


ROOT = Path(__file__).resolve().parent.parent
MANIFEST = ROOT / "deploy/code1_benchmark_inventory.json"
INVENTORY_SHA = "a7c84a08f90669fa91714031aaedf1ffb444d779d1b737d55ad9ffd4a59ddb93"
POLICY = "perf-gate-04-shadow-v1"
WINDOWS = 24
BENCHMARK = "^Benchmark(Code1|IncidentRuntimeAndStore|Reconciliation)$"
SMALL = "^BenchmarkCode1$/^10$"
GROUPS = {"small": (400, (f"-test.bench={SMALL}",)),
          "large": (200, (f"-test.bench={BENCHMARK}", f"-test.skip={SMALL}"))}
SHA256 = re.compile(r"[0-9a-f]{64}\Z")
NUMBER = re.compile(r"\d{1,24}(?:\.\d{1,15})?(?:[eE][+-]?\d{1,2})?\Z")


def digest(data):
    return hashlib.sha256(data).hexdigest()


def file_digest(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def unique_object(items):
    result = {}
    for key, value in items:
        if key in result:
            raise ValueError(f"duplicate JSON key: {key}")
        result[key] = value
    return result


def reject_constant(value):
    raise ValueError(f"invalid JSON constant: {value}")


def decode(text):
    return json.loads(text, object_pairs_hook=unique_object, parse_constant=reject_constant)


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False)


def write_json(path, value):
    with path.open("x", encoding="utf-8", newline="\n") as file:
        file.write(json.dumps(value, indent=2, sort_keys=True, allow_nan=False) + "\n")


def markdown_report(report):
    def fmt(value):
        return "undefined" if value is None else f"{value:.8g}"

    def bounds(values):
        return ", ".join(map(fmt, values)) if values is not None else "undefined"

    lines = ["# PERF-GATE-04 shadow report", "", "Production qualification: false", "",
             f"Method: {report['method_version']}", "",
             f"Mode: {report['provenance']['mode']}", ""]
    if report["provenance"]["mode"] == "historical_replay":
        lines.extend(["Historical comparisons only. No controlled shadow classification.", "",
                      f"Archived candidate: {report['provenance']['candidate']}", "",
                      f"Stage 1 candidate: {report['compatibility']['stage2_candidate']}", "",
                      f"Archive SHA-256: {report['provenance']['archive_sha256']}", "",
                      "## Compatibility", "", *[f"- {note}" for note in report["compatibility"]["notes"]],
                      "", "## Campaign comparisons", "",
                      "| Benchmark | Unit | Campaign | Baseline | Candidate | Change % | Ceiling |",
                      "| --- | --- | ---: | ---: | ---: | ---: | --- |"])
        for metric in report["metrics"].values():
            for campaign in metric["campaigns"]:
                status = "above" if campaign["point_above_ceiling"] else "within"
                lines.append(f"| {metric['benchmark']} | {metric['unit']} | {campaign['campaign']} | "
                             f"{fmt(campaign['baseline_median'])} | {fmt(campaign['candidate_median'])} | "
                             f"{fmt(campaign['change_percent'])} | {status} |")
        lines.extend(["", "## Individual historical observations above the ceiling", "",
                      "| Benchmark | Unit | Campaign | Pair | Order | A | B | Change % |",
                      "| --- | --- | ---: | ---: | --- | ---: | ---: | ---: |"])
        for metric in report["metrics"].values():
            for campaign in metric["campaigns"]:
                for pair in campaign["pairs"]:
                    if pair["above_ceiling"]:
                        lines.append(f"| {metric['benchmark']} | {metric['unit']} | {campaign['campaign']} | "
                                     f"{pair['pair']} | {pair['order']} | {pair['baseline_exact']} | "
                                     f"{pair['candidate_exact']} | {fmt(pair['delta_percent'])} |")
    else:
        lines.extend([f"Seed: {report['plan']['seed']}", "",
                      "| Benchmark | Unit | Layer | Ratio | Ratio interval | Paired delta interval | "
                      "Ceiling contrast interval | Point above | Mixed blocks | Outliers | Classification |",
                      "| --- | --- | --- | ---: | --- | --- | --- | --- | --- | ---: | --- |"])
        above = []
        for identity, metric in report["metrics"].items():
            name = identity.rsplit("|", 1)[0]
            lines.append(f"| {name} | {metric['unit']} | {metric['owner']} | "
                         f"{fmt(metric['ratio_of_medians'])} | {bounds(metric['ratio_interval'])} | "
                         f"{bounds(metric['paired_delta_interval'])} | {bounds(metric['contrast_interval'])} | "
                         f"{metric['point_above_ceiling']} | {metric['consistency']['mixed_block_point_decisions']} | "
                         f"{metric['outlier_count']} | {metric['shadow_status']} |")
            above.extend((name, metric["unit"], pair) for pair in metric["pairs"] if pair["above_ceiling"])
        lines.extend(["", "## Individual observations above the ceiling", ""])
        if above:
            lines.extend(["| Benchmark | Unit | Window | Order | A | B | Change % | Outlier |",
                          "| --- | --- | ---: | --- | ---: | ---: | ---: | --- |"])
            for name, unit, pair in above:
                lines.append(f"| {name} | {unit} | {pair['window']} | {pair['order']} | "
                             f"{pair['A_exact']} | {pair['B_exact']} | {fmt(pair['delta_percent'])} | {pair['outlier']} |")
        else:
            lines.append("None.")
    return "\n".join(lines) + "\n"


def write_reports(path, markdown, build_report):
    if markdown is not None and path.resolve() == markdown.resolve():
        raise ValueError("JSON and Markdown require distinct output paths")
    for output in (path, markdown):
        if output is not None and (output.exists() or output.is_symlink()):
            raise FileExistsError(f"report output already exists: {output}")
    write_json(path, build_report())
    if markdown is not None:
        with markdown.open("x", encoding="utf-8", newline="\n") as file:
            file.write(markdown_report(decode(path.read_text(encoding="utf-8"))))


def inventory():
    manifest = decode(MANIFEST.read_text(encoding="utf-8"))
    if digest(canonical(manifest).encode()) != INVENTORY_SHA:
        raise ValueError("benchmark inventory differs from frozen Stage 1")
    return manifest


def make_plan(seed, window_seconds):
    if type(seed) is not int or not 0 <= seed < 2**64:
        raise ValueError("seed must be an unsigned 64-bit integer")
    if type(window_seconds) is not int or not 1 <= window_seconds <= 86400:
        raise ValueError("window spacing must be 1 to 86400 seconds")
    windows = []
    for window in range(1, WINDOWS + 1):
        def order(phase):
            bit = hashlib.sha256(f"{POLICY}:{seed}:{window}:{phase}".encode()).digest()[0] & 1
            return "BA" if bit else "AB"

        first = order("measured")
        windows.append({"window": window, "warmup": order("warmup"), "measured": [first, first[::-1]]})
    return {"policy": POLICY, "seed": seed, "window_seconds": window_seconds, "inventory_sha256": INVENTORY_SHA,
            "windows": windows}


def sample_schedule(plan):
    if canonical(plan) != canonical(make_plan(plan["seed"], plan["window_seconds"])):
        raise ValueError("execution plan differs from its predeclared seeded schedule")
    index = 0
    for window in plan["windows"]:
        for pair, order in enumerate([window["warmup"], *window["measured"]]):
            for position, side in enumerate(order, 1):
                for group in GROUPS:
                    index += 1
                    yield {"index": index, "window": window["window"], "pair": pair, "order": order,
                           "phase": "measured" if pair else "warmup", "position": position,
                           "side": side, "group": group}


def expected_groups(manifest):
    return {group: {case["benchmark"]: {metric["unit"]: metric["id"] for metric in case["metrics"]}
                    for case in manifest["cases"] if case["operations_per_sample"] == count}
            for group, (count, _) in GROUPS.items()}


def parse_log(text, cases, iterations):
    measured = {}
    seen = set()
    lines = text.splitlines()
    if lines.count("PASS") != 1 or "FAIL" in lines:
        raise ValueError("sample has no unique successful Go benchmark receipt")
    for line in lines:
        if not line.startswith("Benchmark"):
            continue
        row = line.split()
        name = row[0].removesuffix("-2")
        if name not in cases or name in seen or row[0] != name + "-2":
            raise ValueError(f"unknown or duplicate benchmark row: {row[0]}")
        units = cases[name]
        if len(row) != 2 + 2 * len(units) or row[1] != str(iterations):
            raise ValueError(f"invalid operation count or metric count: {name}")
        row_units = set()
        for raw, unit in zip(row[2::2], row[3::2]):
            if unit not in units or unit in row_units or not NUMBER.fullmatch(raw):
                raise ValueError(f"invalid or duplicate metric: {name} {unit} {raw}")
            value = Fraction(raw)
            if value == 0 and unit not in ("B/op", "allocs/op"):
                raise ValueError(f"timing must be positive: {name} {unit}")
            measured[units[unit]] = value
            row_units.add(unit)
        seen.add(name)
    if seen != set(cases):
        raise ValueError(f"missing benchmark rows: {', '.join(sorted(set(cases) - seen))}")
    return measured


def fixtures(manifest):
    return {path: item["sha256"] for path, item in manifest["fixtures"].items()}


def revisions(manifest):
    return {"A": manifest["revisions"]["baseline"], "B": manifest["revisions"]["candidate"]}


def validate_builds(builds, manifest):
    if set(builds) != {"go_version", "gomaxprocs", "sides"} or type(builds["gomaxprocs"]) is not int or builds["gomaxprocs"] != 2:
        raise ValueError("unexpected benchmark build environment")
    if not re.fullmatch(r"go version " + re.escape(manifest["execution"]["toolchain"]) + r" [a-z0-9]+/[a-z0-9]+", builds["go_version"]):
        raise ValueError("benchmark build toolchain differs from Stage 1")
    if set(builds["sides"]) != {"A", "B"}:
        raise ValueError("expected one baseline and one candidate build")
    for label, commit in revisions(manifest).items():
        build = builds["sides"][label]
        if build["revision"] != commit or build["fixture_sha256"] != fixtures(manifest) or not SHA256.fullmatch(build["binary_sha256"]):
            raise ValueError(f"benchmark build identity mismatch: {label}")


def prepare_builds(manifest, scratch, out, env):
    builds = {"go_version": subprocess.check_output(["go", "version"], text=True, env=env).strip(),
              "gomaxprocs": 2, "sides": {}}
    overlay = {}
    for path, identity in manifest["fixtures"].items():
        data = (ROOT / path).read_bytes().replace(b"\r\n", b"\n")
        if digest(data) != identity["sha256"]:
            raise ValueError(f"checkout fixture differs from Stage 1: {path}")
        if identity["source"] == "shared_overlay":
            overlay[path] = data
    trees, binaries = {}, {}
    for label, commit in revisions(manifest).items():
        tree, archive = scratch / label, scratch / f"{label}.zip"
        subprocess.run(["git", "archive", "--format=zip", "--output", str(archive), commit], cwd=ROOT, check=True, timeout=60)
        with zipfile.ZipFile(archive) as source:
            source.extractall(tree)
        for path, expected in fixtures(manifest).items():
            target = tree / path
            data = overlay[path] if path in overlay else target.read_bytes().replace(b"\r\n", b"\n")
            if digest(data) != expected:
                raise ValueError(f"{label} fixture identity mismatch: {path}")
            target.write_bytes(data)
        binary = scratch / (label + (".exe" if os.name == "nt" else ".test"))
        with (out / f"build-{label}.log").open("wb") as log:
            subprocess.run(["go", "test", "-trimpath", "-buildvcs=false", "-c", "-o", str(binary), "."],
                           cwd=tree, env=env, stdout=log, stderr=subprocess.STDOUT, check=True, timeout=240)
        trees[label], binaries[label] = tree, binary
        builds["sides"][label] = {"revision": commit, "fixture_sha256": fixtures(manifest), "binary_sha256": file_digest(binary)}
    validate_builds(builds, manifest)
    return builds, trees, binaries


def log_name(spec):
    return f"{spec['index']:03d}.log"


def checked_log(path, group, cases, expected_hash):
    if path.stat().st_size > 2**20:
        raise ValueError(f"oversized benchmark log: {path.name}")
    raw = path.read_bytes()
    if digest(raw) != expected_hash:
        raise ValueError(f"sample log or executable identity mismatch: {path.name}")
    return parse_log(raw.decode(), cases, GROUPS[group][0])


def run_sample(spec, folder, binary, tree, env, origin, identity):
    iterations, options = GROUPS[spec["group"]]
    path = folder / log_name(spec)
    with tempfile.TemporaryDirectory(prefix="causalatch-shadow-fixture-") as temp, path.open("xb") as output:
        sample_env = env | {"TMPDIR": temp, "TMP": temp, "TEMP": temp}
        start = time.monotonic_ns() - origin
        try:
            code = subprocess.run([str(binary), "-test.run=^$", "-test.benchmem",
                                   f"-test.benchtime={iterations}x", *options],
                                  cwd=tree, env=sample_env, stdout=output, stderr=subprocess.STDOUT, timeout=300).returncode
        except subprocess.TimeoutExpired:
            code = 124
        end = time.monotonic_ns() - origin
    return spec | {"start_ns": start, "end_ns": end, "exit": code,
                   "binary_sha256": identity, "log_sha256": file_digest(path)}


def collect(plan, out, manifest):
    schedule = list(sample_schedule(plan))
    groups = expected_groups(manifest)
    out.mkdir(parents=True, exist_ok=False)
    write_json(out / "plan.json", plan)
    folder = out / "samples"
    folder.mkdir()
    env = dict(os.environ, GOMAXPROCS="2", GOWORK="off", GOTOOLCHAIN="local")
    with tempfile.TemporaryDirectory(prefix="causalatch-shadow-build-") as directory:
        builds, trees, binaries = prepare_builds(manifest, Path(directory), out, env)
        write_json(out / "builds.json", builds)
        origin = time.monotonic_ns()
        window, first_start = 0, 0
        with (out / "samples.jsonl").open("x", encoding="utf-8", newline="\n") as receipts:
            for spec in schedule:
                label = spec["side"]
                new_window = spec["window"] != window
                if new_window:
                    if window:
                        earliest = first_start + plan["window_seconds"] * 10**9
                        while (remaining := earliest - (time.monotonic_ns() - origin)) > 0:
                            time.sleep(remaining / 10**9)
                    window = spec["window"]
                    for side, binary in binaries.items():
                        if file_digest(binary) != builds["sides"][side]["binary_sha256"]:
                            raise ValueError(f"benchmark executable changed before window {window}: {side}")
                row = run_sample(spec, folder, binaries[label], trees[label], env, origin,
                                 builds["sides"][label]["binary_sha256"])
                if new_window:
                    first_start = row["start_ns"]
                receipts.write(canonical(row) + "\n")
                receipts.flush()
                if row["exit"] != 0:
                    raise ValueError(f"benchmark process exited {row['exit']}; see {folder / log_name(spec)}")
                group = spec["group"]
                checked_log(folder / log_name(spec), group, groups[group], row["log_sha256"])


def read_evidence(directory, plan, builds, manifest):
    validate_builds(builds, manifest)
    groups = expected_groups(manifest)
    expected = list(sample_schedule(plan))
    folder = directory / "samples"
    if {file.name for file in folder.iterdir()} != {log_name(spec) for spec in expected}:
        raise ValueError("missing or unexpected raw benchmark logs")
    measured = defaultdict(dict)
    previous_end, first_start, window = 0, 0, 0
    with (directory / "samples.jsonl").open(encoding="utf-8") as receipts:
        for spec, line in zip(expected, receipts, strict=True):
            row = decode(line)
            if any(key not in row or type(row[key]) is not type(value) or row[key] != value for key, value in spec.items()):
                raise ValueError(f"missing, duplicated, or out-of-order sample receipt: {spec['index']}")
            start, end, code = row["start_ns"], row["end_ns"], row["exit"]
            if any(type(value) is not int for value in (start, end, code)) or code != 0 or not previous_end <= start < end:
                raise ValueError(f"invalid or unsuccessful sample process: {spec['index']}")
            if spec["window"] != window:
                if window and start - first_start < plan["window_seconds"] * 10**9:
                    raise ValueError("time windows violate predeclared minimum spacing")
                window, first_start = spec["window"], start
            previous_end = end
            side, group = spec["side"], spec["group"]
            path = folder / log_name(spec)
            if row["binary_sha256"] != builds["sides"][side]["binary_sha256"]:
                raise ValueError(f"sample log or executable identity mismatch: {spec['index']}")
            values = checked_log(path, group, groups[group], row["log_sha256"])
            if spec["phase"] == "measured":
                measured[(window, spec["pair"], side)].update(values)
    return measured


def evaluate(directory, manifest):
    inputs = {name: file_digest(directory / name) for name in ("plan.json", "builds.json", "samples.jsonl")}
    plan = decode((directory / "plan.json").read_text(encoding="utf-8"))
    builds = decode((directory / "builds.json").read_text(encoding="utf-8"))
    measured = read_evidence(directory, plan, builds, manifest)
    if any(file_digest(directory / name) != expected for name, expected in inputs.items()):
        raise ValueError("evidence metadata changed during evaluation")
    draws = bootstrap_windows(plan["seed"], WINDOWS, BOOTSTRAP_DRAWS)
    results = {}
    for case in manifest["cases"]:
        for metric in case["metrics"]:
            name = metric["id"]
            pairs = []
            for window in plan["windows"]:
                number = window["window"]
                for pair, order in enumerate(window["measured"], 1):
                    pairs.append({"window": number, "order": order,
                                  **{side: measured[(number, pair, side)][name] for side in ("A", "B")}})
            results[name] = analyze_metric(pairs, draws) | {"owner": metric["owner"], "unit": metric["unit"],
                                                           "operations_per_sample": case["operations_per_sample"]}
    return {"policy": POLICY, "production_qualification": False, "plan": plan, "builds": builds,
            "method_version": METHOD_VERSION, "inventory_sha256": INVENTORY_SHA,
            "provenance": {"mode": "controlled_format", "metadata_sha256": inputs,
                           "raw_log_identity": "SHA-256 per log in the verified samples.jsonl receipt"},
            "metric_count": len(results), "measured_pairs": WINDOWS * 2, "excluded_warmup_pairs": WINDOWS,
            "ceiling": {"numerator": CEILING.numerator, "denominator": CEILING.denominator, "inclusive": True},
            "interval_method": "nominal 95% percentile bootstrap resampling whole windows",
            "bootstrap_draws": BOOTSTRAP_DRAWS, "metrics": results}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    plan_cmd = commands.add_parser("plan")
    plan_cmd.add_argument("--seed", type=int, required=True)
    plan_cmd.add_argument("--window-seconds", type=int, default=300)
    plan_cmd.add_argument("--out", type=Path, required=True)
    collect_cmd = commands.add_parser("collect")
    collect_cmd.add_argument("--plan", type=Path, required=True)
    collect_cmd.add_argument("--out", type=Path, required=True)
    evaluate_cmd = commands.add_parser("evaluate")
    evaluate_cmd.add_argument("--input", type=Path, required=True)
    evaluate_cmd.add_argument("--out", type=Path, required=True)
    evaluate_cmd.add_argument("--markdown", type=Path)
    history_cmd = commands.add_parser("evaluate-history")
    history_cmd.add_argument("--archive", type=Path, required=True)
    history_cmd.add_argument("--out", type=Path, required=True)
    history_cmd.add_argument("--markdown", type=Path)
    args = parser.parse_args()
    try:
        manifest = inventory()
        if args.command == "plan":
            write_json(args.out, make_plan(args.seed, args.window_seconds))
        elif args.command == "collect":
            collect(decode(args.plan.read_text(encoding="utf-8")), args.out.resolve(), manifest)
        elif args.command == "evaluate":
            write_reports(args.out, args.markdown, lambda: evaluate(args.input, manifest))
        else:
            from perf_shadow_history import replay
            write_reports(args.out, args.markdown, lambda: replay(args.archive, manifest))
    except (ValueError, OSError, TypeError, KeyError, subprocess.SubprocessError) as err:
        print(f"shadow evaluator: {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
