import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import checkpoint_resources as resources

TEST_IMAGE = "sha256:" + "1" * 64


@unittest.skipUnless(os.name == "posix", "checkpoint ownership uses Linux file locks")
class CheckpointResourcesTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)

    def test_active_and_malformed_records_fail_closed(self):
        with resources.new_operation(self.root, "restore", TEST_IMAGE) as op:
            self.assertIsNotNone(resources.owner_fd.get())
            with self.assertRaisesRegex(ValueError, "active"):
                with resources.existing_operation(self.root, op.token):
                    self.fail("active restore became reclaimable")
        self.assertIsNone(resources.owner_fd.get())
        record_path = op.directory / "owner.json"
        for changed in ({"id": "0" * 32}, {"format": 1}, {"container": "foreign"},
                        {"scratch_volume": "foreign"}, {"investigation_volume": "foreign"}):
            with self.subTest(changed=changed):
                record_path.write_text(json.dumps(op.record | changed))
                with self.assertRaisesRegex(ValueError, "invalid checkpoint ownership"):
                    with resources.existing_operation(self.root, op.token):
                        self.fail("wrong owner identity accepted")
        self.assertTrue(op.stage.exists())

    def test_ownership_reservation_stores_the_borrowed_volume_and_plan(self):
        source = {"Name": "original", "Driver": "local", "Scope": "local", "Mountpoint": "/vol/original",
                  "CreatedAt": "2026-12-26T00:00:00Z"}
        with resources.new_operation(self.root, "backup", TEST_IMAGE, source) as op:
            record = json.loads((op.directory / "owner.json").read_bytes())
            self.assertEqual(record["source_warehouse"], source)
            self.assertEqual(record["container"], op.container)
            self.assertEqual(record["scratch_volume"], op.scratch)
            self.assertIsNone(record["investigation_volume"])
        with resources.existing_operation(self.root, op.token) as persisted:
            with patch.object(resources, "volume_info", return_value=source | {"CreatedAt": "different"}):
                with self.assertRaisesRegex(ValueError, "borrowed source volume identity changed"):
                    resources.reclaim(persisted, True)
        self.assertTrue(op.stage.is_dir())

    def test_stage_cleanup_is_explicit_and_repeatable(self):
        with resources.new_operation(self.root, "restore", TEST_IMAGE) as op:
            resources.write(op.stage / "runtime.db", b"temporary evidence")
        with patch.object(resources, "get", return_value=""):
            with resources.existing_operation(self.root, op.token) as op:
                self.assertEqual(resources.reclaim(op, False)["staging_directories"], 1)
                self.assertTrue((op.stage / "runtime.db").exists())
                self.assertEqual(resources.reclaim(op, True)["staging_directories"], 1)
                self.assertEqual(resources.reclaim(op, True)["staging_directories"], 0)
        self.assertTrue((op.directory / "owner.json").is_file())

    def test_unexpected_files_and_active_staging_readers_are_protected(self):
        import fcntl

        with resources.new_operation(self.root, "restore", TEST_IMAGE) as op:
            resources.write(op.stage / "runtime.db", b"temporary evidence")
            resources.write(op.stage / "unrelated", b"preserve")
        with resources.existing_operation(self.root, op.token) as op:
            with self.assertRaisesRegex(ValueError, "unexpected file"):
                resources.reclaim(op, True)
            self.assertEqual((op.stage / "unrelated").read_bytes(), b"preserve")
            (op.stage / "unrelated").unlink()
            with (op.stage / "runtime.db").open("rb") as reader:
                fcntl.flock(reader, fcntl.LOCK_SH)
                with self.assertRaisesRegex(ValueError, "file is in use"):
                    resources.reclaim(op, True)
            self.assertTrue((op.stage / "runtime.db").exists())

    def test_child_retains_ownership_after_parent_closes(self):
        with resources.new_operation(self.root, "restore", TEST_IMAGE) as op:
            child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"],
                                     **resources.inherited_owner())
        try:
            with self.assertRaisesRegex(ValueError, "active"):
                with resources.existing_operation(self.root, op.token):
                    self.fail("in-flight Docker client could lose ownership")
        finally:
            child.kill()
            child.wait()
        with resources.existing_operation(self.root, op.token):
            pass

    def test_any_published_result_is_protected(self):
        with resources.new_operation(self.root, "restore", TEST_IMAGE) as op:
            resources.write(op.stage / "investigation.json", b"marker")
            op.publish()
        with patch.object(resources, "get", side_effect=AssertionError("Docker must not be called")):
            with resources.existing_operation(self.root, op.token) as op:
                with self.assertRaisesRegex(ValueError, "result exists"):
                    resources.reclaim(op, True)
        self.assertEqual((op.final / "investigation.json").read_bytes(), b"marker")

    def test_symlink_and_invalid_id_do_not_reclaim(self):
        with self.assertRaisesRegex(ValueError, "invalid checkpoint operation ID"):
            with resources.existing_operation(self.root, "../../elsewhere"):
                self.fail("invalid operation ID accepted")
        with resources.new_operation(self.root, "restore", TEST_IMAGE) as op:
            op.stage.rmdir()
            unrelated = self.root / "unrelated"
            unrelated.mkdir(mode=0o700)
            op.stage.symlink_to(unrelated, target_is_directory=True)
        with self.assertRaisesRegex(ValueError, "private directory"):
            with resources.existing_operation(self.root, op.token) as op:
                resources.reclaim(op, True)
        self.assertTrue(unrelated.exists())


if __name__ == "__main__":
    unittest.main()
