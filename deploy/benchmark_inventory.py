"""Validate and exercise the frozen CODE-1 benchmark inputs without issuing a verdict."""

import argparse
from collections import Counter
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import zipfile

import qualify_code1 as legacy


ROOT = legacy.ROOT
MANIFEST = Path(__file__).with_name("code1_benchmark_inventory.json")
VERSION_DIGESTS = {
    1: "a7c84a08f90669fa91714031aaedf1ffb444d779d1b737d55ad9ffd4a59ddb93",
}


def unique_object(items):
    result = {}
    for key, value in items:
        if key in result:
            raise ValueError(f"duplicate JSON key: {key}")
        result[key] = value
    return result


def digest(data):
    return hashlib.sha256(data).hexdigest()


def fixture_bytes(path):
    # The canonical comparison inputs use Git LF bytes on both operating systems.
    return path.read_bytes().replace(b"\r\n", b"\n")


def manifest_digest(manifest):
    return digest(json.dumps(manifest, sort_keys=True, separators=(",", ":"), ensure_ascii=True).encode())


def validate(manifest, root=ROOT):
    cases = manifest["cases"]
    expected = legacy.SMALL_CASES | legacy.LARGE_CASES
    names = [case["benchmark"] for case in cases]
    if len(names) != len(set(names)) or set(names) != set(expected):
        raise ValueError("missing, duplicate, or renamed benchmark")
    counts = Counter()
    for case in cases:
        name = case["benchmark"]
        units = [metric["unit"] for metric in case["metrics"]]
        if len(units) != len(set(units)) or set(units) != expected[name]:
            raise ValueError(f"missing, duplicate, or renamed metric in {name}")
        for metric in case["metrics"]:
            unit = metric["unit"]
            if metric["id"] != f"{name}|{unit}" or metric["owner"] != ("A" if unit in {"B/op", "allocs/op"} else "B"):
                raise ValueError(f"unexpected identity or ownership for {name}|{unit}")
            counts[metric["owner"]] += 1
        iterations = legacy.SMALL_ITERATIONS if name in legacy.SMALL_CASES else legacy.LARGE_ITERATIONS
        if case["operations_per_sample"] != iterations:
            raise ValueError(f"unexpected operation count in {name}")
    if counts != {"A": 28, "B": 32}:
        raise ValueError(f"unexpected inventory counts: {counts}")
    for path, identity in manifest["fixtures"].items():
        if digest(fixture_bytes(root / path)) != identity["sha256"]:
            raise ValueError(f"fixture identity mismatch: {path}")
    if VERSION_DIGESTS.get(manifest["inventory_version"]) != manifest_digest(manifest):
        raise ValueError("inventory differs from the reviewed manifest for its version")


def fingerprint_pair(manifest, trees):
    result = {}
    for path, identity in manifest["fixtures"].items():
        hashes = {label: digest((tree / path).read_bytes()) for label, tree in trees.items()}
        if set(hashes.values()) != {identity["sha256"]}:
            raise ValueError(f"comparison inputs differ for {path}: {hashes}")
        result[path] = hashes
    return result


def prepare(manifest, scratch):
    trees = {}
    for label, revision in manifest["revisions"].items():
        tree, archive = scratch / label, scratch / f"{label}.zip"
        subprocess.run(["git", "archive", "--format=zip", "--output", str(archive), revision], cwd=ROOT, check=True)
        with zipfile.ZipFile(archive) as source:
            source.extractall(tree)
        for path, identity in manifest["fixtures"].items():
            source = ROOT / path if identity["source"] == "shared_overlay" else tree / path
            (tree / path).write_bytes(fixture_bytes(source))
        trees[label] = tree
    return trees, fingerprint_pair(manifest, trees)


def run(argv, tree, env, output):
    with output.open("wb") as stream:
        result = subprocess.run(argv, cwd=tree, env=env, stdout=stream, stderr=subprocess.STDOUT, timeout=240)
    if result.returncode:
        raise ValueError(f"command exited {result.returncode}; see {output}")


def read_probe(path, manifest):
    probe, reset_ns = {}, {}
    expected = {case["benchmark"].split("/")[-1]: case["dataset"] for case in manifest["cases"]
                if case["benchmark"].startswith("BenchmarkReconciliation/")}
    for line in path.read_text(encoding="utf-8").splitlines():
        _, marker, fields = line.partition("INVENTORY_FIXTURE ")
        if not marker:
            continue
        name, count, status, start, after, writes, resets, reset = fields.split()
        if name in probe or name not in expected:
            raise ValueError(f"unexpected reconciliation probe case: {name}")
        spec = expected[name]
        if (int(count), status, int(writes), int(resets)) != (
                spec["records"], spec["outcome"], spec["committed_transactions"], spec["reset_transactions"]):
            raise ValueError(f"reconciliation probe disagrees with inventory: {name}")
        probe[name] = {"records": int(count), "status": status, "initial_sha256": start, "result_sha256": after,
                       "commit_transactions": int(writes), "reset_transactions": int(resets)}
        reset_ns[name] = int(reset)
    if set(probe) != set(expected):
        raise ValueError("reconciliation probe does not cover all frozen cases")
    return probe, reset_ns


def verify_inputs(manifest, out):
    out = out.resolve()
    out.mkdir(parents=True, exist_ok=False)
    env = dict(os.environ, GOMAXPROCS="2", GOWORK="off")
    report = {"inventory_version": manifest["inventory_version"], "revisions": manifest["revisions"],
              "go": subprocess.check_output(["go", "version"], text=True).strip(), "builds": {}}
    with tempfile.TemporaryDirectory(prefix="causalatch-inventory-") as directory:
        scratch = Path(directory)
        trees, identities = prepare(manifest, scratch)
        report["fixture_sha256"] = identities
        for label, tree in trees.items():
            binary = scratch / (label + (".exe" if os.name == "nt" else ".test"))
            run(["go", "test", "-trimpath", "-buildvcs=false", "-c", "-o", str(binary), "."], tree, env, out / f"{label}-build.log")
            probe_path = out / f"{label}-probe.log"
            run([str(binary), "-test.v", "-test.run=^(TestBenchmarkInventoryReconciliationFixtures|TestDurableSyntheticBenchmark.*)$"],
                tree, env, probe_path)
            proof, reset_ns = read_probe(probe_path, manifest)
            for name, options, cases, count in (
                ("small", [f"-test.bench={legacy.SMALL_RUN}"], legacy.SMALL_CASES, legacy.SMALL_ITERATIONS),
                ("large", [f"-test.bench={legacy.BENCHMARK}", f"-test.skip={legacy.SMALL_RUN}"], legacy.LARGE_CASES, legacy.LARGE_ITERATIONS),
            ):
                output = out / f"{label}-{name}.log"
                run([str(binary), "-test.run=^$", "-test.benchmem", f"-test.benchtime={count}x", *options], tree, env, output)
                legacy.benchmark_metrics(output, cases, count)
            report["builds"][label] = {"executable_sha256": digest(binary.read_bytes()), "observed_metrics": 60,
                                       "reconciliation": proof, "untimed_reset_ns": reset_ns}
        if report["builds"]["baseline"]["reconciliation"] != report["builds"]["candidate"]["reconciliation"]:
            raise ValueError("baseline and candidate reconciliation fixture evidence differs")
    (out / "equivalence.json").write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--verify-inputs", type=Path, metavar="NEW_OUTPUT_DIRECTORY")
    args = parser.parse_args()
    try:
        manifest = json.loads(MANIFEST.read_text(encoding="utf-8"), object_pairs_hook=unique_object)
        validate(manifest)
        if args.verify_inputs:
            verify_inputs(manifest, args.verify_inputs)
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as err:
        print(err, file=sys.stderr)
        return 1
    print("CODE-1 benchmark inventory v1: 60 metrics (Layer A 28, Layer B 32)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
