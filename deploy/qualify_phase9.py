"""Run paired full-scale qualification without retrying failed trials."""

import argparse
import hashlib
import json
import os
import platform
import re
import shutil
import subprocess
import tempfile
import time
import uuid
import zipfile
from pathlib import Path


BASELINE = "887c134967ffb3c1b349b9812a13cbef6323aa50"
PROJECT = "causalatch-perf"
HARNESS = (
    "phase5_load_test.go", "phase5_resources_test.go", "phase7_live_test.go",
    "phase8_live_test.go", "qualification_test.go",
)
WORKLOADS = {
    "phase5-10000": ("^TestPhase5LivePerformance$/^10000$", "TestPhase5LivePerformance/10000"),
    "phase7-20000": ("^TestPhase7LivePolling$/^20000$", "TestPhase7LivePolling/20000"),
    "phase8-restart": ("^TestPhase8LiveRestartDuringRead$", "TestPhase8LiveRestartDuringRead"),
}
CONTAINERS = tuple(f"{PROJECT}-{service}-1" for service in ("clickhouse", "normalizer", "collector"))
ROOT = Path(__file__).resolve().parent.parent


def capture(args, cwd=ROOT):
    return subprocess.check_output(args, cwd=cwd, text=True).strip()


def run(args, logfile, cwd, env=None, timeout=180):
    with logfile.open("wb") as output:
        try:
            return subprocess.run(args, cwd=cwd, env=env, stdout=output, stderr=subprocess.STDOUT,
                                  timeout=timeout, check=False).returncode
        except subprocess.TimeoutExpired:
            output.write(f"\nqualification command timed out after {timeout}s\n".encode())
            return 124


def export_source(commit, tree, archive):
    subprocess.run(["git", "archive", "--format=zip", "--output", str(archive), commit],
                   cwd=ROOT, check=True)
    with zipfile.ZipFile(archive) as source:
        source.extractall(tree)
    for name in HARNESS:
        shutil.copyfile(ROOT / name, tree / name)


def test_evidence(logfile, expected):
    diagnostics = []
    metrics = []
    observed = False
    for line in logfile.read_text(encoding="utf-8", errors="replace").splitlines():
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            diagnostics.append(line)
            continue
        if event.get("Action") == "pass" and event.get("Test") == expected:
            observed = True
        output = event.get("Output", "").strip()
        if any(field in output for field in (
            "qualification_", "persisted_ms=", "alloc_bytes_per_request=", "sampled_peak_",
            "return_codes=", "body_bytes=", "cumulative_gc_cpu_seconds=",
        )):
            metrics.append(output.split(": ", 1)[-1])
        if re.search(r"expected |unexpected |failed|timeout|missing|before restart injection|sql status", output, re.I):
            diagnostics.append(output)
    return observed, metrics, diagnostics


def measure_resources(case, tree, command, env):
    # The test can finish before the CLI's first sample. Keep initial and
    # recovery snapshots and identify the in-flight stream separately.
    stats = ["docker", "stats", "--format", "{{json .}}"]
    run(stats + ["--no-stream", *CONTAINERS], case / "resources-before.jsonl", tree, timeout=15)
    with (case / "resources-during.jsonl").open("wb") as samples:
        with subprocess.Popen(stats + list(CONTAINERS), cwd=tree, stdout=samples, stderr=subprocess.STDOUT) as sampler:
            try:
                start = time.monotonic()
                code = run(command, case / "go-test.jsonl", tree, env)
                elapsed = round(time.monotonic() - start, 3)
            finally:
                sampler.terminate()
                try:
                    sampler.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    sampler.kill()
    run(stats + ["--no-stream", *CONTAINERS], case / "resources-after.jsonl", tree, timeout=15)
    return code, elapsed


def resource_evidence(case):
    samples = {name: [] for name in CONTAINERS}
    scale = {"B": 1, "KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30}
    for stage in ("before", "during", "after"):
        for line in (case / f"resources-{stage}.jsonl").read_text(encoding="utf-8", errors="replace").splitlines():
            try:
                row = json.loads(line)
                size, _, _ = row["MemUsage"].partition("/")
                match = re.fullmatch(r"\s*([\d.]+)\s*(B|KiB|MiB|GiB)\s*", size)
                if not match:
                    continue
                memory = int(float(match[1]) * scale[match[2]])
                if memory:
                    samples[row["Name"]].append((stage, float(row["CPUPerc"].rstrip("%")), memory))
            except (ValueError, KeyError, TypeError):
                continue
    evidence = []
    missing = []
    for name, observations in samples.items():
        during = [row for row in observations if row[0] == "during"]
        if not observations:
            missing.append(name)
            continue
        selected = during or observations
        evidence.append(
            f"container={name} samples={len(observations)} in_flight={len(during)} "
            f"scope={'during' if during else 'before/after'} "
            f"sampled_peak_cpu_pct={max(row[1] for row in selected):.2f} "
            f"sampled_peak_memory_bytes={max(row[2] for row in selected)}"
        )
    return evidence, missing


def run_trial(tree, folder, label, run_id, number):
    folder.mkdir(parents=True)
    override = folder / "compose.qualification.json"
    override.write_text(json.dumps({
        "services": {"normalizer": {"image": f"causalatch-qualification-{label}:{run_id}"}},
        "volumes": {"clickhouse-data": {"name": f"causalatch-qualification-{run_id}-{label}-{number}"}},
    }), encoding="utf-8")
    compose = ["docker", "compose", "-p", PROJECT, "-f", "compose.yaml",
               "-f", "compose.perf.yaml", "-f", str(override)]
    env = os.environ | {
        "CAUSALATCH_QUALIFICATION": "1", "CAUSALATCH_PERF": "1",
        "CAUSALATCH_PERF_STATS": "0", "CAUSALATCH_PERF_SMOKE": "0",
        "CAUSALATCH_PERF_RESTART": "1",
    }
    results = []
    try:
        setup = run(compose + ["up", "-d", "--build", "--wait", "--wait-timeout", "90"],
                    folder / "setup.log", tree)
        if setup == 0:
            run(compose + ["images", "--format", "json"], folder / "images.json", tree)
        for workload, (selector, expected) in WORKLOADS.items():
            case = folder / workload
            case.mkdir()
            raw = case / "go-test.jsonl"
            evidence, missing = [], []
            if setup == 0:
                code, elapsed = measure_resources(
                    case, tree, ["go", "test", "-count=1", "-v", "-json", ".", "-run", selector], env)
                evidence, missing = resource_evidence(case)
            else:
                code, elapsed = setup, 0
                raw.write_text(f"setup failed with exit {setup}; see ../setup.log\n", encoding="utf-8")
            observed, metrics, diagnostics = test_evidence(raw, expected)
            if missing:
                diagnostics.append("Docker resource data missing for " + ", ".join(missing))
            run(compose + ["logs", "--no-color", "--timestamps"], case / "services.log", tree)
            run(compose + ["ps", "--all", "--format", "json"], case / "containers.json", tree)
            if setup == 0:
                run(compose + ["exec", "-T", "clickhouse", "clickhouse-client", "--query",
                               "SELECT toString(type), exception_code, query_duration_ms, read_rows FROM system.query_log "
                               "WHERE exception_code != 0 ORDER BY event_time_microseconds DESC LIMIT 100"],
                    case / "clickhouse-errors.tsv", tree)
            results.append({
                "workload": workload, "revision": label, "trial": number,
                "pass": code == 0 and observed and not missing, "exit": code, "seconds": elapsed,
                "metrics": metrics + evidence, "diagnostics": diagnostics,
                "directory": case.relative_to(folder.parent.parent).as_posix(),
            })
    finally:
        down = run(compose + ["down", "--volumes", "--timeout", "5"], folder / "cleanup.log", tree)
        if down:
            for result in results:
                result["pass"] = False
                result["diagnostics"].append(f"disposable stack cleanup failed with exit {down}")
    return results


def write_report(output, metadata, results):
    (output / "results.json").write_text(json.dumps({"metadata": metadata, "results": results}, indent=2), encoding="utf-8")
    lines = ["# Phase 9 qualification trials", "", f"Baseline {metadata['baseline']}",
             f"Candidate {metadata['candidate']}", "",
             "| Pair | Revision | Workload | Status | Command wall time | Diagnostics |",
             "| ---: | --- | --- | --- | ---: | --- |"]
    for row in results:
        directory = row["directory"]
        status = "PASS" if row["pass"] else "FAIL"
        lines.append(f"| {row['trial']} | {row['revision']} | {row['workload']} | {status} | {row['seconds']} s | "
                     f"[Test]({directory}/go-test.jsonl) · [Services]({directory}/services.log) |")
    for row in results:
        lines += ["", f"## Pair {row['trial']} {row['revision']} {row['workload']}", ""]
        lines += ["    " + line for line in row["metrics"] + row["diagnostics"]]
    (output / "report.md").write_text("\n".join(lines) + "\n", encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--trials", type=int, choices=(3, 5), required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    if capture(["docker", "ps", "-aq", "--filter", f"label=com.docker.compose.project={PROJECT}"]):
        parser.error(f"stop the existing {PROJECT} Compose project before qualification")
    output = args.out.resolve()
    output.mkdir(parents=True, exist_ok=False)
    candidate = capture(["git", "rev-parse", "HEAD"])
    metadata = {
        "baseline": BASELINE, "candidate": candidate, "trial_pairs": args.trials,
        "platform": platform.platform(), "go": capture(["go", "version"]),
        "docker": capture(["docker", "version", "--format", "{{json .}}"]),
        "docker_host": capture(["docker", "info", "--format", "{{.NCPU}} CPUs, {{.MemTotal}} bytes RAM"]),
        "harness_sha256": {name: hashlib.sha256((ROOT / name).read_bytes()).hexdigest() for name in HARNESS},
    }
    run_id = uuid.uuid4().hex[:10]
    results = []
    with tempfile.TemporaryDirectory(prefix="causalatch-qualify-") as scratch:
        scratch = Path(scratch)
        for label, revision in (("baseline", BASELINE), ("candidate", candidate)):
            export_source(revision, scratch / label, scratch / f"{label}.zip")
        for number in range(1, args.trials + 1):
            order = ("baseline", "candidate") if number % 2 else ("candidate", "baseline")
            for label in order:
                print(f"Pair {number}/{args.trials}: {label}", flush=True)
                rows = run_trial(scratch / label, output / f"pair-{number}" / label, label, run_id, number)
                for row in rows:
                    print(f"  {row['workload']}: {'PASS' if row['pass'] else 'FAIL'} ({row['seconds']} s)", flush=True)
                results.extend(rows)
                write_report(output, metadata, results)
    return 0 if all(row["pass"] for row in results) else 1


if __name__ == "__main__":
    raise SystemExit(main())
