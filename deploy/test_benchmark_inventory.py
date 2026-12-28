import copy
import json
from pathlib import Path
import tempfile
import unittest

import benchmark_inventory as inventory


class BenchmarkInventoryTests(unittest.TestCase):
    def setUp(self):
        self.manifest = json.loads(inventory.MANIFEST.read_text(encoding="utf-8"))

    def test_all_sixty_metrics_and_ownership(self):
        inventory.validate(self.manifest)
        metrics = [metric for case in self.manifest["cases"] for metric in case["metrics"]]
        self.assertEqual(len({metric["id"] for metric in metrics}), 60)
        self.assertEqual(sum(metric["owner"] == "A" for metric in metrics), 28)
        self.assertEqual(sum(metric["owner"] == "B" for metric in metrics), 32)

    def test_manifest_requires_timing_boundary(self):
        del self.manifest["cases"][0]["timing_boundary"]
        with self.assertRaisesRegex(ValueError, "reviewed manifest"):
            inventory.validate(self.manifest)

    def test_rejects_duplicate_metric(self):
        metrics = self.manifest["cases"][0]["metrics"]
        metrics.append(copy.deepcopy(metrics[0]))
        with self.assertRaisesRegex(ValueError, "duplicate, or renamed metric"):
            inventory.validate(self.manifest)

    def test_rejects_missing_metric(self):
        self.manifest["cases"][0]["metrics"].pop()
        with self.assertRaisesRegex(ValueError, "missing, duplicate"):
            inventory.validate(self.manifest)

    def test_rejects_renamed_benchmark(self):
        self.manifest["cases"][0]["benchmark"] += "-renamed"
        with self.assertRaisesRegex(ValueError, "renamed benchmark"):
            inventory.validate(self.manifest)

    def test_rejects_changed_fixture(self):
        self.manifest["fixtures"]["phase5_benchmark_test.go"]["sha256"] = "0" * 64
        with self.assertRaisesRegex(ValueError, "fixture identity mismatch"):
            inventory.validate(self.manifest)

    def test_rejects_duplicate_json_key(self):
        with self.assertRaisesRegex(ValueError, "duplicate JSON key"):
            json.loads('{"unit":"B/op","unit":"ns/op"}', object_pairs_hook=inventory.unique_object)

    def test_rejects_different_staged_definitions(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            trees = {label: root / label for label in ("candidate", "baseline")}
            for tree in trees.values():
                tree.mkdir()
                for path in self.manifest["fixtures"]:
                    (tree / path).write_bytes(inventory.fixture_bytes(inventory.ROOT / path))
            inventory.fingerprint_pair(self.manifest, trees)
            target = trees["candidate"] / "reconciliation_benchmark_test.go"
            target.write_bytes(target.read_bytes() + b"\n// fixture mismatch\n")
            with self.assertRaisesRegex(ValueError, "comparison inputs differ"):
                inventory.fingerprint_pair(self.manifest, trees)
