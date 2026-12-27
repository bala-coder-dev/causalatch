import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import qualify_code1 as gate


CASE = "BenchmarkCode1/20000/list"


class PerformanceGateCommandTests(unittest.TestCase):
    def fixture(self, changes=(10000, 10000, 10000)):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        out = Path(temp.name)
        trials = []
        for campaign in gate.CAMPAIGNS:
            for pair in gate.PAIRS:
                for side in gate.SIDES:
                    trials.append({"campaign": campaign, "pair": pair, "revision": side, "exit": 0, "small_exit": 0})
                    large, small, _ = gate.raw_paths(out, campaign, pair, side)
                    for log, cases, iterations in (
                        (large, gate.LARGE_CASES, gate.LARGE_ITERATIONS),
                        (small, gate.SMALL_CASES, gate.SMALL_ITERATIONS),
                    ):
                        lines = []
                        for name, units in cases.items():
                            metrics = []
                            for unit in sorted(units):
                                value = changes[campaign - 1] if side == "candidate" and name == CASE and unit == "p95-ns" else 10000
                                metrics.extend((str(value), unit))
                            lines.append(" ".join([name + "-2", str(iterations), *metrics]))
                        log.write_text("\n".join([*lines, "PASS"]) + "\n", encoding="utf-8")
        report = {"policy": gate.POLICY, "baseline": gate.BASELINE, "candidate": "a" * 40,
                  "gomaxprocs": 2, "fixture_sha256": {name: "b" * 64 for name in gate.FIXTURES},
                  "iterations_per_sample": {"small_runtime": gate.SMALL_ITERATIONS, "other_cases": gate.LARGE_ITERATIONS},
                  "trials": trials, "contention_exit": 0}
        (out / "collection.json").write_text(json.dumps(report), encoding="utf-8")
        rows = [{"trial": pair, "workload": work, "revision": side, "availability_pct": 100, "reads": {"p95_ms": 1}}
                for pair in gate.PAIRS for work in ("single", "sustained") for side in gate.SIDES]
        (out / "contention.jsonl").write_text("\n".join(map(json.dumps, rows)) + "\n", encoding="utf-8")
        return out

    def assert_verdict(self, out, performance, functional=True, contention=True):
        completed = subprocess.run([sys.executable, "-B", str(Path(gate.__file__).resolve()),
                                    "--evaluate", "--out", str(out)], capture_output=True, text=True, check=False)
        self.assertEqual(completed.returncode, int(not (performance and functional and contention)),
                         completed.stdout + completed.stderr)
        report = json.loads((out / "results.json").read_text(encoding="utf-8"))
        self.assertEqual(report["functional_pass"], functional)
        self.assertEqual(report["performance_pass"], performance)
        self.assertEqual(report["contention_pass"], contention)
        return report

    def test_large_regression_fails_despite_successful_functional_runs(self):
        self.assert_verdict(self.fixture((11840,) * 3), performance=False)

    def test_exact_ten_percent_is_inclusive(self):
        self.assert_verdict(self.fixture((11000,) * 3), performance=True)

    def test_above_ten_percent_fails(self):
        self.assert_verdict(self.fixture((11001,) * 3), performance=False)

    def test_measured_improvement_passes(self):
        self.assert_verdict(self.fixture((9314,) * 3), performance=True)

    def test_one_favorable_confirmation_cannot_erase_unresolved_failure(self):
        self.assert_verdict(self.fixture((11840, 9314, 11001)), performance=False)

    def test_two_complete_confirmations_retain_the_initial_excursion(self):
        result = self.assert_verdict(self.fixture((11840, 9314, 11000)), performance=True)
        metric = next(m for m in result["metrics"] if m["case"] == CASE and m["unit"] == "p95-ns")
        self.assertEqual([c["pass"] for c in metric["campaigns"]], [False, True, True])
        self.assertEqual(metric["campaigns"][0]["change_pct"], "18.4000")

    def test_missing_baseline_or_candidate_measurement_fails(self):
        for side in gate.SIDES:
            with self.subTest(side=side):
                out = self.fixture()
                large, _, _ = gate.raw_paths(out, 3, 5, side)
                large.unlink()
                self.assert_verdict(out, performance=False)

    def test_malformed_duplicate_and_nonfinite_metrics_fail(self):
        for replacement in ("nonsense p95-ns", "NaN p95-ns", "+Inf p95-ns",
                            "10000 p50-ns", "10000 unexpected-unit"):
            with self.subTest(replacement=replacement):
                out = self.fixture()
                log, _, _ = gate.raw_paths(out, 1, 1, "baseline")
                log.write_text(log.read_text(encoding="utf-8").replace("10000 p95-ns", replacement, 1), encoding="utf-8")
                self.assert_verdict(out, performance=False)

    def test_incomplete_confirmatory_campaign_fails(self):
        out = self.fixture((11840, 9314, 9314))
        path = out / "collection.json"
        report = json.loads(path.read_text(encoding="utf-8"))
        report["trials"].pop()
        path.write_text(json.dumps(report), encoding="utf-8")
        self.assert_verdict(out, performance=False, functional=False)

    def test_contention_failure_is_independent(self):
        out = self.fixture()
        path = out / "contention.jsonl"
        path.write_text(path.read_text(encoding="utf-8").replace('"p95_ms": 1', '"p95_ms": 75'), encoding="utf-8")
        self.assert_verdict(out, performance=True, contention=False)
