import json
from pathlib import Path
from fractions import Fraction
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import perf_shadow as shadow
from perf_shadow_stats import analyze_metric, bootstrap_windows


def synthetic_evidence(directory, scenario="aa", seed=20260404):
    """Write a complete fixture in the real collection format, including raw logs."""
    manifest = shadow.inventory()
    plan = shadow.make_plan(seed, 1)
    builds = {"go_version": "go version go1.27.5 linux/amd64", "gomaxprocs": 2, "sides": {
        side: {"revision": revision, "fixture_sha256": shadow.fixtures(manifest),
               "binary_sha256": shadow.digest(f"synthetic-{side}".encode())}
        for side, revision in shadow.revisions(manifest).items()
    }}
    directory.mkdir()
    folder = directory / "samples"
    folder.mkdir()
    shadow.write_json(directory / "plan.json", plan)
    shadow.write_json(directory / "builds.json", builds)
    groups = shadow.expected_groups(manifest)
    with (directory / "samples.jsonl").open("x", encoding="utf-8") as receipts:
        for spec in shadow.sample_schedule(plan):
            side, group = spec["side"], spec["group"]
            value = 1000
            if scenario == "regression" and side == "B":
                value = 1150
            if scenario == "order_bias" and spec["position"] == 2:
                value = 1200
            if spec["phase"] == "warmup" and side == "B":
                value = 1000000
            rows = [f"{name}-2 {shadow.GROUPS[group][0]} " + " ".join(f"{value} {unit}" for unit in units)
                    for name, units in groups[group].items()]
            raw = ("\n".join([*rows, "PASS"]) + "\n").encode()
            (folder / shadow.log_name(spec)).write_bytes(raw)
            start = (spec["window"] - 1) * 2_000_000_000 + spec["index"] * 100
            row = spec | {"start_ns": start, "end_ns": start + 1, "exit": 0, "log_sha256": shadow.digest(raw),
                          "binary_sha256": builds["sides"][side]["binary_sha256"]}
            receipts.write(shadow.canonical(row) + "\n")
    return plan, builds, manifest


def constant_pairs(candidate, baseline=100):
    return [{"window": window, "order": order, "A": Fraction(baseline), "B": Fraction(candidate)}
            for window in range(1, 25) for order in ("AB", "BA")]


class StatisticalTests(unittest.TestCase):
    def test_inclusive_threshold_and_genuine_regression(self):
        draws = bootstrap_windows(17, 24, 128)
        for value, status, contrast in ((100, "within_ceiling", -10), (110, "within_ceiling", 0),
                                        (Fraction(11001, 100), "above_ceiling", 0.01), (115, "above_ceiling", 5)):
            with self.subTest(value=value):
                result = analyze_metric(constant_pairs(value), draws)
                self.assertEqual(result["shadow_status"], status)
                self.assertEqual(result["contrast_interval"], [contrast, contrast])
                self.assertEqual(result["paired_delta_interval"], [float(value - 100)] * 2)

    def test_zero_baseline_uses_exact_contrast(self):
        draws = bootstrap_windows(17, 24, 128)
        for value, status in ((0, "within_ceiling"), (1, "above_ceiling")):
            result = analyze_metric(constant_pairs(value, 0), draws)
            self.assertEqual(result["shadow_status"], status)
            self.assertIsNone(result["ratio_of_medians"])
            self.assertIsNone(result["ratio_interval"])
            self.assertIsNone(result["pairs"][0]["delta_percent"])

    def test_window_resampling_keeps_opposite_order_and_reports_order_effect(self):
        pairs = constant_pairs(100)
        for pair in pairs:
            if pair["order"] == "AB":
                pair["B"] = Fraction(120)
            else:
                pair["A"] = Fraction(120)
        result = analyze_metric(pairs, bootstrap_windows(5, 24, 128))
        self.assertEqual(result["ratio_interval"], [1, 1])
        self.assertEqual(result["order_effect"]["AB"]["delta"]["median"], 20)
        self.assertEqual(result["order_effect"]["BA"]["delta"]["median"], -20)
        self.assertEqual(result["order_effect"]["BA_minus_AB_median_delta"], -40)

    def test_dispersion_outlier_retention_and_inconclusive_interval(self):
        pairs = constant_pairs(100)
        pairs[-1]["B"] = Fraction(400)
        result = analyze_metric(pairs, bootstrap_windows(9, 24, 128))
        self.assertEqual(len(result["pairs"]), 48)
        self.assertTrue(result["pairs"][-1]["outlier"])
        self.assertEqual(result["paired_delta"], {"median": 0, "mad": 0, "min": 0, "max": 300})
        for i, pair in enumerate(pairs):
            pair["B"] = Fraction(100 if i < 24 else 120)
        result = analyze_metric(pairs, bootstrap_windows(9, 24, 256))
        self.assertEqual(result["shadow_status"], "inconclusive")
        self.assertLess(result["contrast_interval"][0], 0)
        self.assertGreater(result["contrast_interval"][1], 0)

    def test_asymmetric_tail_retained_without_moving_paired_median(self):
        pairs = constant_pairs(105)
        pairs[-2]["B"], pairs[-1]["B"] = Fraction(92), Fraction(1200)
        result = analyze_metric(pairs, bootstrap_windows(5, 24, 512))
        self.assertEqual(result["shadow_status"], "within_ceiling")
        self.assertEqual(result["paired_delta_interval"], [5, 5])
        self.assertEqual(result["paired_delta"], {"median": 5, "mad": 0, "min": -8, "max": 1100})
        self.assertEqual(result["outlier_count"], 2)
        self.assertEqual(result["above_ceiling_pair_count"], 1)
        self.assertEqual(result["pairs"][-1]["B_exact"], "1200")

    def test_high_variance_and_disagreeing_blocks_keep_inconclusive_point(self):
        pairs = constant_pairs(100)
        for pair in pairs:
            pair["B"] = Fraction((105, 115, 120)[(pair["window"] - 1) // 8])
        result = analyze_metric(pairs, bootstrap_windows(17, 24, 2048))
        self.assertEqual(result["shadow_status"], "inconclusive")
        self.assertTrue(result["point_above_ceiling"])
        self.assertTrue(result["consistency"]["mixed_block_point_decisions"])
        self.assertEqual([b["point_above_ceiling"] for b in result["consistency"]["blocks"]],
                         [False, True, True])
        self.assertEqual(result["above_ceiling_pair_count"], 32)


class ShadowEvidenceTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.dirname = self.root / "evidence"
        self.plan, self.builds, self.manifest = synthetic_evidence(self.dirname)

    def test_schedule_is_balanced_seeded_and_preregistered(self):
        order = self.plan["windows"]
        self.assertEqual(len(order), 24)
        self.assertTrue(all(set(row["measured"]) == {"AB", "BA"} for row in order))
        self.assertEqual(self.plan, shadow.make_plan(self.plan["seed"], 1))
        self.assertNotEqual(order, shadow.make_plan(self.plan["seed"] + 1, 1)["windows"])
        schedule = list(shadow.sample_schedule(self.plan))
        self.assertEqual(len([row for row in schedule if row["phase"] == "warmup"]), 96)
        order[0]["measured"][0] = order[0]["measured"][0][::-1]
        with self.assertRaisesRegex(ValueError, "predeclared"):
            list(shadow.sample_schedule(self.plan))

    def test_all_metrics_warmup_exclusion_and_report_determinism(self):
        def cli(path, markdown):
            with patch.object(sys, "argv", ["perf_shadow.py", "evaluate", "--input", str(self.dirname),
                                            "--out", str(path), "--markdown", str(markdown)]), \
                 patch.object(shadow, "BOOTSTRAP_DRAWS", 128):
                self.assertEqual(shadow.main(), 0)

        first, second = self.root / "first.json", self.root / "second.json"
        first_md, second_md = self.root / "first.md", self.root / "second.md"
        cli(first, first_md)
        cli(second, second_md)
        self.assertEqual(first.read_bytes(), second.read_bytes())
        self.assertEqual(first_md.read_bytes(), second_md.read_bytes())
        report = json.loads(first.read_text())
        self.assertEqual(first_md.read_text(), shadow.markdown_report(report))
        self.assertEqual(report["provenance"]["metadata_sha256"]["samples.jsonl"],
                         shadow.file_digest(self.dirname / "samples.jsonl"))
        self.assertFalse(report["production_qualification"])
        self.assertEqual((report["metric_count"], report["measured_pairs"], report["excluded_warmup_pairs"]), (60, 48, 24))
        self.assertEqual(sum(m["owner"] == "A" for m in report["metrics"].values()), 28)
        for metric in report["metrics"].values():
            self.assertEqual(metric["ratio_of_medians"], 1)
            self.assertEqual(metric["shadow_status"], "within_ceiling")
            self.assertEqual(len(metric["pairs"]), 48)

    def test_report_never_overwrites_existing_markdown(self):
        first, markdown = self.root / "report.json", self.root / "report.md"
        markdown.write_text("retained")
        with self.assertRaises(FileExistsError):
            shadow.write_reports(first, markdown, lambda: self.fail("report should not run"))
        self.assertFalse(first.exists())
        self.assertEqual(markdown.read_text(), "retained")

    def test_complete_synthetic_regression(self):
        other = self.root / "regression"
        synthetic_evidence(other, "regression")
        with patch.object(shadow, "BOOTSTRAP_DRAWS", 128):
            report = shadow.evaluate(other, self.manifest)
        self.assertEqual({m["shadow_status"] for m in report["metrics"].values()}, {"above_ceiling"})

    def read(self):
        return shadow.read_evidence(self.dirname, self.plan, self.builds, self.manifest)

    def edit_receipts(self, modify):
        file = self.dirname / "samples.jsonl"
        rows = [json.loads(line) for line in file.read_text().splitlines()]
        modify(rows)
        file.write_text("\n".join(map(json.dumps, rows)) + "\n", encoding="utf-8")

    def test_missing_warmup_log_rejected(self):
        (self.dirname / "samples/001.log").unlink()
        with self.assertRaisesRegex(ValueError, "missing or unexpected"):
            self.read()

    def test_incomplete_measurement_rejected(self):
        self.edit_receipts(lambda rows: rows.pop())
        with self.assertRaisesRegex(ValueError, "shorter"):
            self.read()

    def test_duplicate_measurement_rejected(self):
        self.edit_receipts(lambda rows: rows.__setitem__(4, rows[3]))
        with self.assertRaisesRegex(ValueError, "duplicated"):
            self.read()

    def test_failed_process_rejected(self):
        self.edit_receipts(lambda rows: rows[4].update(exit=124))
        with self.assertRaisesRegex(ValueError, "unsuccessful"):
            self.read()

    def test_changing_binary_or_fixture_rejected(self):
        path = next(iter(self.builds["sides"]["B"]["fixture_sha256"]))
        before = self.builds["sides"]["B"]["fixture_sha256"][path]
        self.builds["sides"]["B"]["fixture_sha256"][path] = "0" * 64
        with self.assertRaisesRegex(ValueError, "build identity mismatch"):
            self.read()
        self.builds["sides"]["B"]["fixture_sha256"][path] = before
        self.edit_receipts(lambda rows: rows[4].update(binary_sha256="0" * 64))
        with self.assertRaisesRegex(ValueError, "executable identity mismatch"):
            self.read()

    def test_log_tampering_and_bad_count_rejected(self):
        path = self.dirname / "samples/005.log"
        raw = path.read_bytes().replace(b" 400 ", b" 399 ")
        path.write_bytes(raw)
        with self.assertRaisesRegex(ValueError, "log or executable identity mismatch"):
            self.read()
        self.edit_receipts(lambda rows: rows[4].update(log_sha256=shadow.digest(raw)))
        with self.assertRaisesRegex(ValueError, "operation count"):
            self.read()

    def test_corrupted_metric_even_with_matching_hash_rejected(self):
        path = self.dirname / "samples/005.log"
        raw = path.read_bytes().replace(b"1000 ns/op", b"NaN ns/op")
        path.write_bytes(raw)
        self.edit_receipts(lambda rows: rows[4].update(log_sha256=shadow.digest(raw)))
        with self.assertRaisesRegex(ValueError, "invalid or duplicate metric"):
            self.read()

    def test_duplicate_benchmark_row_and_missing_metric_rejected(self):
        raw = (self.dirname / "samples/005.log").read_text()
        row = raw.splitlines()[0]
        cases = shadow.expected_groups(self.manifest)["small"]
        with self.assertRaisesRegex(ValueError, "duplicate benchmark row"):
            shadow.parse_log(row + "\n" + raw, cases, 400)
        with self.assertRaisesRegex(ValueError, "metric count"):
            shadow.parse_log(raw.replace("1000 ns/op ", "", 1), cases, 400)

    def test_window_spacing_and_process_overlap_rejected(self):
        def shift(rows):
            for row in rows[12:24]:
                row["start_ns"] -= 1_500_000_000
                row["end_ns"] -= 1_500_000_000
        self.edit_receipts(shift)
        with self.assertRaisesRegex(ValueError, "minimum spacing"):
            self.read()
        self.edit_receipts(lambda rows: rows[1].update(start_ns=rows[0]["start_ns"]))
        with self.assertRaisesRegex(ValueError, "sample process"):
            self.read()

    def test_fresh_process_and_temporary_fixture_directory_for_each_sample(self):
        created = []

        def process(argv, **kwargs):
            created.append((argv, kwargs["env"]["TMPDIR"]))
            self.assertTrue(Path(created[-1][1]).is_dir())
            kwargs["stdout"].write(b"PASS\n")
            return subprocess.CompletedProcess(argv, 0)

        folder = self.root / "processes"
        folder.mkdir()
        schedule = list(shadow.sample_schedule(self.plan))
        with patch.object(shadow.subprocess, "run", side_effect=process):
            for spec in schedule[:2]:
                shadow.run_sample(spec, folder, self.root / "binary", self.root, {}, 0, "identity")
        self.assertEqual(len(created), 2)
        self.assertNotEqual(created[0][1], created[1][1])
        self.assertIn("-test.benchtime=400x", created[0][0])
        self.assertIn("-test.benchtime=200x", created[1][0])
        self.assertTrue(all(not Path(path).exists() for _, path in created))

    def test_collection_stops_at_zero_timing_and_keeps_receipt(self):
        binaries = {side: self.root / side for side in ("A", "B")}
        for side, binary in binaries.items():
            binary.write_bytes(f"synthetic-{side}".encode())
        output = self.root / "rejected"

        def sample(spec, folder, binary, tree, env, origin, identity):
            original = (self.dirname / "samples/001.log").read_bytes()
            value = b"1000000" if spec["side"] == "B" else b"1000"
            raw = original.replace(value + b" p50-ns", b"0 p50-ns", 1)
            self.assertNotEqual(raw, original)
            (folder / shadow.log_name(spec)).write_bytes(raw)
            return spec | {"exit": 0, "start_ns": 1, "end_ns": 2, "log_sha256": shadow.digest(raw), "binary_sha256": identity}

        with patch.object(shadow, "prepare_builds", return_value=(self.builds, dict.fromkeys(binaries, self.root), binaries)), \
             patch.object(shadow, "run_sample", side_effect=sample) as run:
            with self.assertRaisesRegex(ValueError, "timing must be positive"):
                shadow.collect(self.plan, output, self.manifest)
        self.assertEqual(run.call_count, 1)
        self.assertIn(b"0 p50-ns", (output / "samples/001.log").read_bytes())
        self.assertEqual(len((output / "samples.jsonl").read_text().splitlines()), 1)
