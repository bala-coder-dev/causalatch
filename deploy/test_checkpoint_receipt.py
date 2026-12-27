import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

import checkpoint


RECEIPT = {
    "RuntimeTx": 2, "SpoolTx": 3,
    "Spool": {
        "Endpoint": "http://clickhouse:8123/",
        "TableUUID": "e0239fcf-51eb-4bf4-8f5f-4361171881ef",
        "Identities": 0, "OutstandingSpans": 0, "OutstandingBytes": 0, "Mismatch": False,
    },
}


class CheckpointReceiptTests(unittest.TestCase):
    def capture(self, output, status=0, hold=False, expect=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            stage = root / "stage"
            stage.mkdir()
            op = SimpleNamespace(stage=stage, token="fixture", container="worker", image="image", final=root / "fixture",
                                 publish=Mock())
            args = SimpleNamespace(binary="helper", runtime="runtime", spool="spool")
            if hold:
                for name in ("runtime.db", "telemetry.db"):
                    (stage / name).write_bytes(b"fixture")
            script = (
                "import sys\n"
                f"sys.stdout.buffer.write({output!r})\nsys.stdout.buffer.flush()\n"
                + ("sys.stdin.buffer.read()\n" if hold else "")
                + ("sys.stderr.write('runtime storage: original fixture error\\n')\n" if status else "")
                + f"sys.exit({status})\n"
            )
            launch = subprocess.Popen
            stderr_path = root / "helper.stderr"
            with (
                stderr_path.open("wb") as stderr,
                patch.object(checkpoint.subprocess, "Popen",
                             side_effect=lambda *a, **kw: launch(
                                 [sys.executable, "-c", script], stderr=stderr, **kw)),
                patch.object(checkpoint, "fence_source",
                             return_value=("volume", "normalizer", RECEIPT["Spool"]["Endpoint"])),
                patch.object(checkpoint, "start_warehouse") as start,
                patch.object(checkpoint, "stop_warehouse"),
                patch.object(checkpoint, "schema", return_value="ddl"),
                patch.object(checkpoint, "warehouse_digest", return_value={"rows": 0}),
                patch.object(checkpoint, "sql"),
                patch.object(checkpoint, "run"),
                patch("builtins.print") as output_path,
            ):
                if expect:
                    with self.assertRaisesRegex(ValueError, expect):
                        checkpoint.capture_owned(args, op)
                    op.publish.assert_not_called()
                    output_path.assert_not_called()
                    self.assertFalse((stage / "sealed").exists())
                    self.assertFalse((stage / "manifest.json").exists())
                    if not hold:
                        start.assert_not_called()
                        self.assertEqual(list(stage.iterdir()), [])
                else:
                    checkpoint.capture_owned(args, op)
                    start.assert_called_once_with(op, "volume")
                    op.publish.assert_called_once_with()
                    output_path.assert_called_once_with(op.final)
                    self.assertTrue((stage / "sealed").is_file())
                    self.assertEqual(json.loads((stage / "manifest.json").read_bytes())["binding"], RECEIPT)

            expected = "runtime storage: original fixture error" if status else ""
            self.assertEqual(stderr_path.read_text().strip(), expected)

    def test_failing_helper_with_empty_stdout(self):
        self.capture(b"", status=7, expect=r"helper failed \(exit status 7\)")

    def test_failing_helper_with_partial_stdout(self):
        self.capture(b'{"Spool":', status=8, expect=r"helper failed \(exit status 8\)")

    def test_successful_helper_with_empty_stdout(self):
        self.capture(b"", expect="returned no metadata receipt")

    def test_successful_helper_with_malformed_json(self):
        self.capture(b'{broken}\n', expect="returned malformed JSON metadata")

    def test_successful_helper_with_invalid_metadata(self):
        self.capture(b'{}\n', expect="returned invalid metadata fields")

    def test_successful_helper_with_valid_receipt(self):
        self.capture(json.dumps(RECEIPT).encode() + b"\n", hold=True)

    def test_helper_failure_after_valid_receipt_blocks_publication(self):
        self.capture(json.dumps(RECEIPT).encode() + b"\n", hold=True, status=9,
                     expect=r"helper failed \(exit status 9\)")
