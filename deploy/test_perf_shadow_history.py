import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch
import zipfile

import perf_shadow as shadow
import perf_shadow_history as history


ARCHIVE = shadow.ROOT / "data/perf-gate-01/bench-final.zip"


class HistoricalArchiveValidationTests(unittest.TestCase):
    def test_incomplete_archive_rejected_before_parsing(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "incomplete.zip"
            with zipfile.ZipFile(path, "w") as archive:
                archive.writestr("collection.json", "{}")
            with self.assertRaisesRegex(ValueError, "missing, duplicate, or unexpected"):
                history.read_archive(path)

    def test_wrong_archive_digest_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "changed.zip"
            path.write_bytes(b"not the archived benchmark")
            with self.assertRaisesRegex(ValueError, "archive SHA-256"):
                history.replay(path, shadow.inventory())


@unittest.skipUnless(ARCHIVE.is_file(), "preserved, untracked PERF-GATE-01 archive unavailable")
class PreservedHistoryTests(unittest.TestCase):
    def test_real_archive_retains_every_metric_pair_and_excursion(self):
        report = history.replay(ARCHIVE, shadow.inventory())
        self.assertFalse(report["production_qualification"])
        self.assertFalse(report["compatibility"]["controlled_compatible"])
        self.assertEqual((report["metric_count"], report["campaign_comparison_count"], report["paired_samples"]),
                         (60, 180, 15))
        self.assertEqual(len(report["provenance"]["archive_entries_sha256"]), 98)
        self.assertEqual(sum(m["owner"] == "A" for m in report["metrics"].values()), 28)
        self.assertEqual(sum(m["owner"] == "B" for m in report["metrics"].values()), 32)
        self.assertNotEqual(report["provenance"]["candidate"], report["compatibility"]["stage2_candidate"])
        for row in report["metrics"].values():
            self.assertTrue(row["historical_two_of_three"])
            self.assertNotIn("shadow_status", row)
            self.assertEqual([len(c["pairs"]) for c in row["campaigns"]], [5, 5, 5])
        self.assertEqual({(x["metric"], x["campaign"]) for x in report["excursions"]}, {
            ("BenchmarkCode1/10/checkpoint-validation|ns/op", 2),
            ("BenchmarkCode1/10/conditional|p99-ns", 1),
            ("BenchmarkCode1/10/list|p99-ns", 1),
            ("BenchmarkCode1/20000/conditional|p99-ns", 2),
            ("BenchmarkCode1/20000/list|p95-ns", 3),
        })

    def test_duplicate_and_missing_trial_records_rejected(self):
        files = history.read_archive(ARCHIVE)
        original = json.loads(files["collection.json"])
        trials = original["trials"]
        for replacement, message in (([*trials, trials[0]], "duplicate"), (trials[:-1], "incomplete")):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                history.read_trials(files, original | {"trials": replacement}, shadow.inventory())

    def test_disagreeing_archived_campaign_rejected(self):
        files = history.read_archive(ARCHIVE)
        collection = json.loads(files["collection.json"])
        archived = json.loads(files["results.json"])
        archived["metrics"][0]["campaigns"][0]["candidate"] = "0"
        with patch.object(history, "read_archive", return_value=files | {
            "results.json": json.dumps(archived).encode()
        }), self.assertRaisesRegex(ValueError, "campaign verdict mismatch"):
            history.replay(ARCHIVE, shadow.inventory())

    def test_repeat_reports_match_when_archive_path_differs(self):
        manifest = shadow.inventory()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            copy = root / "different-name.zip"
            shutil.copyfile(ARCHIVE, copy)
            for index, archive in enumerate((ARCHIVE, copy)):
                shadow.write_reports(root / f"{index}.json", root / f"{index}.md",
                                     lambda: history.replay(archive, manifest))
            for suffix in ("json", "md"):
                self.assertEqual((root / f"0.{suffix}").read_bytes(), (root / f"1.{suffix}").read_bytes())
            md = (root / "0.md").read_text()
            self.assertEqual(md.count("| above |"), 5)
            self.assertIn("Production qualification: false", md)
