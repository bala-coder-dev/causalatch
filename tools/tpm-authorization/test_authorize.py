from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from copy import deepcopy
import hashlib
import io
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import rfc8785
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import x25519

import authorize as auth
import cng
from cng import CNGError, PlatformKey, PROVIDER


class InputTests(unittest.TestCase):
    def test_duplicate_members_and_nonfinite_values(self):
        for raw in (b'{"a":1,"a":2}', b'{"a":NaN}'):
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                auth.parse(raw)

    def test_paths_reject_escape_and_windows_case_alias(self):
        for paths in (["../fixture"], ["C:/file"], ["A/x", "a/X"], ["file."]):
            with self.subTest(paths=paths), self.assertRaises(ValueError):
                auth.validate_paths(paths)

    def test_fixture_changed_during_hashing_is_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            fixture = root / "fixture.txt"
            fixture.write_bytes(b"original")
            original_hash = hashlib.file_digest

            def during_hash(stream, algorithm):
                digest = original_hash(stream, algorithm)
                fixture.write_bytes(b"changed fixture contents")
                return digest

            with patch("authorize.hashlib.file_digest", side_effect=during_hash):
                with self.assertRaisesRegex(ValueError, "changed during hashing"):
                    auth.file_digest(root, "fixture.txt")
            self.assertEqual(auth.file_digest(root, "fixture.txt"), hashlib.sha256(fixture.read_bytes()).hexdigest())

    def test_wrong_provider_rejected_before_opening_any_provider(self):
        with patch("cng.native") as native:
            with self.assertRaisesRegex(CNGError, "not the Microsoft Platform"):
                PlatformKey(provider="Microsoft Software Key Storage Provider")
            native.assert_not_called()

    def test_missing_platform_provider_fails_closed(self):
        with patch("cng.native", side_effect=CNGError("Platform KSP unavailable")):
            with self.assertRaisesRegex(CNGError, "unavailable"):
                with PlatformKey():
                    self.fail("unexpected signing fallback")


@unittest.skipUnless(os.name == "nt", "requires Windows and the provisioned test key")
class PlatformAuthorization(unittest.TestCase):
    now = 1700000000

    @classmethod
    def setUpClass(cls):
        # Missing hardware or key is a test failure on the intended Windows host.
        with PlatformKey() as key:
            cls.public = key.public_key
            cls.fingerprint = auth.public_identity(cls.public)

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.ledger = self.root / "replay.sqlite"
        auth.initialize_ledger(self.ledger)
        for path in ("workflow.yml", "benchmark.json", "fixture.txt"):
            (self.root / path).write_bytes(f"synthetic {path}\n".encode())
        self.spec = {"repository": auth.REPOSITORY, "commit": "1" * 40, "workflow": "workflow.yml",
                     "benchmark_config": "benchmark.json", "fixtures": ["fixture.txt"]}
        self.target = auth.binding(self.spec, self.root)

    def signed(self, target=None, lifetime=300):
        with PlatformKey() as key:
            return auth.sign(self.target if target is None else target, key, self.now, lifetime)

    def verify(self, raw, expected=None, now=None):
        return auth.verify(raw, self.target if expected is None else expected, self.public,
                           self.fingerprint, self.ledger, lambda: self.now if now is None else now)

    def test_valid_signature_verified_independently_after_reopening_key(self):
        raw = self.signed()
        with PlatformKey() as key:
            self.assertEqual(auth.public_identity(key.public_key), self.fingerprint)
        report = self.verify(raw)
        self.assertEqual(report["status"], "accepted")
        self.assertEqual(report["public_key_sha256"], self.fingerprint)

    def test_cng_reports_zero_export_policy_after_reopen(self):
        for _ in range(2):
            with PlatformKey() as key:
                self.assertEqual(key.number(key.key, "Export Policy"), 0)
                self.assertEqual(key.impl_type & 1, 1)
                self.assertEqual(key.number(key.key, "Key Type"), 0)

    def test_zero_key_type_opens_current_user_key_with_silent_flag_only(self):
        api = cng.native()
        with (patch("cng.native", return_value=api),
              patch.object(api, "NCryptOpenKey", wraps=api.NCryptOpenKey) as open_key):
            with PlatformKey() as key:
                self.assertEqual(key.number(key.key, "Key Type"), 0x00)
            open_key.assert_called_once()
            self.assertEqual(open_key.call_args.args[3:], (0, 0x40))

    def test_nonzero_key_type_is_rejected_before_public_key_access(self):
        original = PlatformKey.number
        for indicator in (0x01, 0x20, 0x80000000):
            def read_property(key, handle, name):
                return indicator if name == "Key Type" else original(key, handle, name)

            with (self.subTest(indicator=indicator),
                  patch.object(PlatformKey, "number", read_property),
                  patch.object(PlatformKey, "read_public_key") as read_public):
                with self.assertRaisesRegex(CNGError, "expected a current-user"):
                    with PlatformKey():
                        self.fail("machine or unknown key scope was accepted")
                read_public.assert_not_called()

    def test_missing_actual_cng_key_rejected(self):
        with self.assertRaisesRegex(CNGError, "open current-user key failed"):
            with PlatformKey("CausaLatch-Synthetic-Intentionally-Nonexistent-Key-7d18dd"):
                self.fail("unexpected key")

    def test_unsupported_platform_implementation_rejected(self):
        with patch.object(PlatformKey, "number", return_value=2):
            with self.assertRaisesRegex(CNGError, "unsupported hardware provider"):
                with PlatformKey(provider=PROVIDER):
                    self.fail("unexpected signing fallback")

    def test_nonzero_export_policy_rejected(self):
        original = PlatformKey.number

        def read_property(key, handle, name):
            return 1 if name == "Export Policy" else original(key, handle, name)

        with patch.object(PlatformKey, "number", read_property):
            with self.assertRaisesRegex(CNGError, "export policy must be zero"):
                with PlatformKey():
                    self.fail("export-enabled key reached the signing interface")

    def test_modified_commit_rejected(self):
        raw = self.signed()
        changed = auth.binding(self.spec | {"commit": "2" * 40}, self.root)
        with self.assertRaisesRegex(ValueError, "inputs mismatch"):
            self.verify(raw, changed)
        self.assertEqual(self.verify(raw)["status"], "accepted")

    def test_wrong_repository_and_same_workflow_bytes_at_other_path_rejected(self):
        raw = self.signed()
        (self.root / "other.yml").write_bytes((self.root / "workflow.yml").read_bytes())
        with self.assertRaisesRegex(ValueError, "invalid repository or commit"):
            auth.binding(self.spec | {"repository": "untrusted/causalatch"}, self.root)
        other = auth.binding(self.spec | {"workflow": "other.yml"}, self.root)
        with self.assertRaisesRegex(ValueError, "inputs mismatch"):
            self.verify(raw, other)
        self.assertEqual(self.verify(raw)["status"], "accepted")

    def test_modified_workflow_fixture_and_benchmark_hash_rejected(self):
        raw = self.signed()
        for name in ("workflow.yml", "fixture.txt", "benchmark.json"):
            path = self.root / name
            original = path.read_bytes()
            path.write_bytes(original + b"modified")
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, "inputs mismatch"):
                self.verify(raw, auth.binding(self.spec, self.root))
            path.write_bytes(original)

    def test_invalid_signature_and_altered_signed_commit_rejected(self):
        original = auth.parse(self.signed())
        for mode in ("signature", "commit"):
            envelope = deepcopy(original)
            if mode == "signature":
                signature = envelope["signature"]
                envelope["signature"] = ("A" if signature[0] != "A" else "B") + signature[1:]
            else:
                envelope["manifest"]["inputs"]["commit"] = "2" * 40
            with self.subTest(mode=mode), self.assertRaisesRegex(ValueError, "invalid signature"):
                self.verify(rfc8785.dumps(envelope))

    def test_wrong_trusted_fingerprint_rejected(self):
        with self.assertRaisesRegex(ValueError, "fingerprint mismatch"):
            auth.verify(self.signed(), self.target, self.public, "0" * 64, self.ledger, lambda: self.now)

    def test_wrong_public_key_algorithm_rejected_even_with_matching_fingerprint(self):
        other = x25519.X25519PublicKey.from_public_bytes(b"\x42" * 32)
        der = other.public_bytes(serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)
        with self.assertRaisesRegex(ValueError, "trusted key must be ECDSA P-256"):
            auth.verify(self.signed(), self.target, other, hashlib.sha256(der).hexdigest(),
                        self.ledger, lambda: self.now)

    def test_noncanonical_valid_json_rejected(self):
        raw = self.signed()
        with self.assertRaisesRegex(ValueError, "non-canonical"):
            self.verify(raw + b"\n")

    def test_truncated_ambiguous_and_unknown_manifest_fields_do_not_consume(self):
        raw = self.signed()
        envelope = auth.parse(raw)
        extra = {**envelope, "manifest": {**envelope["manifest"], "algorithm": "P-384"}}
        for malformed in (raw[:-1], raw.replace(b'"commit":', b'"co\\u006dmit":"extra","commit":', 1),
                          rfc8785.dumps(extra), b"\xff" + raw):
            with self.subTest(malformed=malformed[:25]), self.assertRaises(ValueError):
                self.verify(malformed)
        self.assertEqual(self.verify(raw)["status"], "accepted")

    def test_invalid_signature_encodings_do_not_consume(self):
        raw = self.signed()
        envelope = auth.parse(raw)
        signature = envelope["signature"]
        # The final base64url character has four zero padding bits for 64 bytes.
        alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
        alias = signature[:-1] + alphabet[alphabet.index(signature[-1]) + 1]
        for invalid in (signature[:-1], signature + "=", alias):
            with self.subTest(invalid=invalid), self.assertRaisesRegex(ValueError, "signature encoding"):
                self.verify(rfc8785.dumps(envelope | {"signature": invalid}))
        self.assertEqual(self.verify(raw)["status"], "accepted")

    def test_expiry_boundary_and_future_issuance(self):
        raw = self.signed(lifetime=3)
        with self.assertRaisesRegex(ValueError, "expired or not yet valid"):
            self.verify(raw, now=self.now + 3)
        with self.assertRaisesRegex(ValueError, "expired or not yet valid"):
            self.verify(raw, now=self.now - 1)
        self.assertEqual(self.verify(raw, now=self.now + 2)["status"], "accepted")

    def test_reused_nonce_rejected_for_same_or_different_inputs(self):
        other = self.target | {"commit": "3" * 40}
        with patch("authorize.secrets.token_hex", return_value="c" * 64):
            first, second = self.signed(), self.signed(other)
        self.verify(first)
        with self.assertRaisesRegex(ValueError, "reused nonce"):
            self.verify(first)
        with self.assertRaisesRegex(ValueError, "reused nonce"):
            self.verify(second, other)

    def test_duplicate_authorization_rejected_with_fresh_nonce(self):
        first, second = self.signed(), self.signed()
        self.assertNotEqual(auth.parse(first)["manifest"]["nonce"], auth.parse(second)["manifest"]["nonce"])
        self.verify(first)
        with self.assertRaisesRegex(ValueError, "duplicate authorization inputs"):
            self.verify(second)

    def test_concurrent_consumers_have_one_winner(self):
        raw = self.signed()

        def attempt(_):
            try:
                return self.verify(raw)["status"]
            except ValueError as error:
                return str(error)

        with ThreadPoolExecutor(max_workers=4) as pool:
            results = list(pool.map(attempt, range(4)))
        self.assertCountEqual(results, ["accepted", *(["reused nonce"] * 3)])

    def test_missing_and_invalid_ledger_fail_closed(self):
        raw = self.signed()
        self.ledger = self.root / "missing.sqlite"
        with self.assertRaises(sqlite3.Error):
            self.verify(raw)
        self.assertFalse(self.ledger.exists())
        self.ledger.write_bytes(b"synthetic corruption")
        with self.assertRaises(sqlite3.Error):
            self.verify(raw)
        self.assertEqual(self.ledger.read_bytes(), b"synthetic corruption")

    def test_altered_schema_fails_closed_before_replay_consumption(self):
        raw = self.signed()
        with closing(sqlite3.connect(self.ledger)) as db, db:
            db.execute("CREATE TRIGGER synthetic_no_insert BEFORE INSERT ON consumed BEGIN SELECT RAISE(IGNORE); END")
        for _ in range(2):
            with self.assertRaisesRegex(ValueError, "unexpected replay ledger schema"):
                self.verify(raw)
        with closing(sqlite3.connect(self.ledger)) as db, db:
            self.assertEqual(db.execute("SELECT count(*) FROM consumed").fetchone(), (0,))
            db.execute("DROP TRIGGER synthetic_no_insert")
        self.assertEqual(self.verify(raw)["status"], "accepted")

    def test_process_exit_before_and_after_sqlite_commit(self):
        raw = self.signed()
        manifest = auth.parse(raw)["manifest"]
        payload = json.dumps([str(self.ledger), manifest, auth.digest_json(manifest), self.now])
        script = """
import json, os, sys
from pathlib import Path
import authorize as auth
path, manifest, digest, now = json.loads(sys.argv[1])
if sys.argv[2] == 'before':
    connect = auth.sqlite3.connect
    def traced(*args, **kwargs):
        db = connect(*args, **kwargs)
        def on_sql(statement):
            if statement == 'COMMIT':
                os._exit(91)
        db.set_trace_callback(on_sql)
        return db
    auth.sqlite3.connect = traced
auth.consume(Path(path), manifest, digest, lambda: now)
os._exit(92)
"""
        for boundary, expected_exit in (("before", 91), ("after", 92)):
            result = subprocess.run([sys.executable, "-B", "-c", script, payload, boundary],
                                    cwd=Path(__file__).resolve().parent, capture_output=True, timeout=15)
            self.assertEqual(result.returncode, expected_exit, result.stderr.decode(errors="replace"))
        with self.assertRaisesRegex(ValueError, "reused nonce"):
            self.verify(raw)

    def test_older_valid_ledger_snapshot_characterizes_rollback_limit(self):
        raw = self.signed()
        older_snapshot = self.ledger.read_bytes()
        self.assertEqual(self.verify(raw)["status"], "accepted")
        with self.assertRaisesRegex(ValueError, "reused nonce"):
            self.verify(raw)
        # A privileged owner can restore an entire valid earlier database.
        self.ledger.write_bytes(older_snapshot)
        self.assertEqual(self.verify(raw)["status"], "accepted")

    def test_cli_emits_machine_readable_rejection(self):
        spec = self.root / "spec.json"
        spec.write_text(json.dumps(self.spec))
        public = self.root / "public.pem"
        raw = self.root / "invalid.json"
        auth.write_new(raw, b"{}")
        with (patch("sys.argv", ["authorize.py", "inspect-key", "--public-key", str(public)]),
              patch("sys.stdout", new_callable=io.StringIO)):
            self.assertEqual(auth.main(), 0)
        args = ["authorize.py", "verify", "--spec", str(spec), "--root", str(self.root),
                "--ledger", str(self.ledger), "--public-key", str(public),
                "--fingerprint", self.fingerprint, "--authorization", str(raw)]
        with patch("sys.argv", args), patch("sys.stdout", new_callable=io.StringIO) as output:
            self.assertEqual(auth.main(), 1)
            self.assertEqual(json.loads(output.getvalue())["status"], "rejected")
