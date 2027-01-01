"""Local Windows/SQLite fault injection. No production files or services."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from copy import deepcopy
from dataclasses import replace
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
from threading import Barrier
import unittest

import rfc8785
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

import test_phase3 as vectors
from phase3 import client, journal, wire
from phase3.policy import Snapshot, TimeWindow


CRASH_CHILD = """
import json, os, sqlite3, sys
from pathlib import Path
from cryptography.hazmat.primitives.serialization import load_der_public_key
from phase3.journal import WitnessJournal
from phase3.policy import Enrollment, Policy, TimeWindow

stage, path = sys.argv[1:]
data = json.loads(Path(path).read_text(encoding='utf-8'))
enrollments = {key: Enrollment(role, principal, load_der_public_key(bytes.fromhex(public)))
               for key, (role, principal, public) in data['pins'].items()}
policy = Policy('offline-demo', '0000000000000001', 'a-service', 'w-service', data['target'], enrollments)
journal = WitnessJournal(Path(data['db']), (policy,), lambda: TimeWindow(*data['time']))
if stage == 'before':
    os._exit(80)
connect = sqlite3.connect
class Connection(sqlite3.Connection):
    def __exit__(self, *args):
        result = super().__exit__(*args)
        if stage == 'after_commit' and args[0] is None:
            os._exit(83)
        return result
def traced(*args, **kwargs):
    db = connect(*args, factory=Connection, **kwargs)
    def on_sql(statement):
        statement = statement.upper()
        if stage == 'during' and statement.startswith('UPDATE JOURNAL_HEAD'):
            os._exit(81)
        if stage == 'before_commit' and statement == 'COMMIT':
            os._exit(82)
        if stage == 'reopen' and statement.startswith('PRAGMA INTEGRITY_CHECK'):
            os._exit(85)
    db.set_trace_callback(on_sql)
    return db
sqlite3.connect = traced
if stage == 'reopen':
    journal.recover()
else:
    receipt = journal.consume(bytes.fromhex(data['proposal']), 'a-service', 'requester-1')
    if stage == 'before_delivery' and receipt['status'] == 'consumed':
        os._exit(84)
raise AssertionError('fault injection boundary was not reached')
"""


@unittest.skipUnless(os.name == "nt", "requires Windows and the provisioned TPM test key")
class WitnessJournalTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        vectors.Phase3Validation.setUpClass()

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.demo = vectors.Phase3Validation()
        self.demo.setUp()
        self.policy = self.demo.witness_policy
        target = deepcopy(self.demo.target)
        target["commit"] = "2" * 40
        self.other = self.demo.policy(target=target)
        self.now = self.demo.time
        self.db = self.new_db("witness.sqlite")

    def new_db(self, name, policies=None):
        db = journal.WitnessJournal(self.root / name, (self.policy, self.other) if policies is None else policies,
                                    lambda: self.now)
        db.initialize()
        return db

    def proposal(self, db=None, policy=None, head=None, challenge_nonce="e" * 64, manifest_nonce=None):
        db = self.db if db is None else db
        policy = self.policy if policy is None else policy
        head = db.recover() if head is None else head
        header = dict(policy.context)
        demo = self.demo
        challenge = demo.signed("challenge", demo.challenge_body | header | {
            "operation_id": policy.operation_id, "approved_target_hash": policy.target_hash,
            "challenge_nonce": challenge_nonce}, "authority")
        request = wire.decode(client.sign_request(policy, "requester-1", challenge, demo.time))
        if manifest_nonce is not None:
            request = wire.decode(demo.signed("request", request["body"] | {"manifest_nonce": manifest_nonce}, "client"))
        approval = demo.signed("operator_approval", demo.approval_body | header | {
            "operation_id": policy.operation_id, "request_hash": wire.object_hash("request-envelope", request).hex()}, "operator")
        return demo.signed("journal_proposal", header | {
            "seq": f"{head.sequence + 1:016x}", "previous_entry_hash": head.head, "event_type": "CONSUME",
            "operation_id": policy.operation_id, "payload": {"challenge": wire.decode(challenge),
                                                               "request": request, "approval": wire.decode(approval)}}, "authority")

    def consume(self, proposal, db=None):
        return (self.db if db is None else db).consume(proposal, "a-service", "requester-1")

    def race(self, proposals):
        barrier = Barrier(len(proposals), timeout=10)

        def submit(raw):
            barrier.wait()
            try:
                return self.consume(raw)
            except ValueError as error:
                return str(error)

        with ThreadPoolExecutor(max_workers=len(proposals)) as pool:
            return list(pool.map(submit, proposals))

    def alter(self, sql, params=(), db=None):
        with closing(sqlite3.connect((self.db if db is None else db).path)) as connection, connection:
            connection.execute(sql, params)

    def test_concurrent_duplicate_submissions_receive_one_receipt(self):
        raw = self.proposal()
        results = self.race([raw] * 4)
        self.assertEqual(sum(isinstance(result, dict) for result in results), 1)
        self.assertEqual(sum("supplied head" in result for result in results if isinstance(result, str)), 3)
        self.assertEqual(self.db.recover().sequence, 1)

    def test_concurrent_distinct_proposals_need_current_head(self):
        first = self.proposal()
        second = self.proposal(policy=self.other, challenge_nonce="f" * 64)
        results = self.race([first, second])
        self.assertEqual(sum(isinstance(result, dict) for result in results), 1)
        winner = next(result for result in results if isinstance(result, dict))
        loser = self.other if winner["operation_id"] == self.policy.operation_id else self.policy
        fresh = self.proposal(policy=loser, challenge_nonce="0" * 64)
        self.assertEqual(self.consume(fresh)["sequence"], "0000000000000002")
        self.assertEqual(self.db.recover().operations, {self.policy.operation_id, self.other.operation_id})

    def test_duplicate_operation_and_both_nonces_with_fresh_predecessor(self):
        nonce = "b" * 64
        self.consume(self.proposal(manifest_nonce=nonce))
        cases = ((self.policy, "f" * 64, "c" * 64, "operation already recorded"),
                 (self.other, "e" * 64, "c" * 64, "replayed challenge nonce"),
                 (self.other, "f" * 64, nonce, "replayed manifest nonce"))
        for policy, challenge, manifest, reason in cases:
            with self.subTest(reason=reason), self.assertRaisesRegex(ValueError, reason):
                self.consume(self.proposal(policy=policy, challenge_nonce=challenge, manifest_nonce=manifest))
        self.assertEqual(self.db.recover().sequence, 1)

    def test_predecessor_and_sequence_conflict_do_not_append(self):
        for snapshot in (Snapshot(0, "a" * 64), Snapshot(1, self.db.genesis)):
            with self.subTest(snapshot=snapshot), self.assertRaisesRegex(ValueError, "supplied head"):
                self.consume(self.proposal(head=snapshot))
        self.assertEqual(self.db.recover().sequence, 0)

    def test_invalid_approval_and_expiry_under_writer_lock(self):
        envelope = wire.decode(self.proposal())
        envelope["body"]["payload"]["approval"] = None
        invalid = self.demo.signed("journal_proposal", envelope["body"], "authority")
        with self.assertRaisesRegex(ValueError, "approval required"):
            self.consume(invalid)
        raw = self.proposal()
        self.now = TimeWindow(self.demo.now + 101, self.demo.now + 102)
        with self.assertRaisesRegex(ValueError, "expired"):
            self.consume(raw)
        self.assertEqual(self.db.recover().sequence, 0)

    def test_clock_failure_before_commit_rolls_back_event_and_head(self):
        raw = self.proposal()
        for later, reason in ((TimeWindow(self.demo.now + 101, self.demo.now + 102), "expired"),
                              (TimeWindow(self.demo.now - 1, self.demo.now), "time regressed")):
            clock = iter((self.now, later))
            with self.subTest(reason=reason), self.assertRaisesRegex(ValueError, reason):
                self.consume(raw, replace(self.db, clock=lambda: next(clock)))
            self.assertEqual(self.db.recover().sequence, 0)
            self.assertIsNone(self.db.lookup(wire.object_hash("proposal-envelope", wire.decode(raw)).hex()))

    def test_forged_or_uncommitted_receipt_rejected(self):
        raw = self.proposal()
        digest = wire.object_hash("proposal-envelope", wire.decode(raw)).hex()
        self.assertIsNone(self.db.lookup(digest))
        with self.assertRaisesRegex(ValueError, "does not match"):
            self.db.verify_receipt(rfc8785.dumps({"proposal_digest": digest, "status": "consumed"}))
        receipt = self.consume(raw)
        self.assertEqual(self.db.verify_receipt(rfc8785.dumps(receipt)), receipt)
        for field, changed in (("execution_allowed", True), ("previous_hash", "0" * 64),
                               ("event_hash", "0" * 64), ("verification", {})):
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, "does not match"):
                self.db.verify_receipt(rfc8785.dumps(receipt | {field: changed}))

    def test_tampering_deleted_reordered_truncated_and_bad_heads(self):
        self.consume(self.proposal())
        self.consume(self.proposal(policy=self.other, challenge_nonce="f" * 64))
        original = self.db.path.read_bytes()
        with closing(sqlite3.connect(self.db.path)) as connection:
            event1 = connection.execute("SELECT entry FROM journal_events WHERE seq=1").fetchone()[0]
            event2 = connection.execute("SELECT entry FROM journal_events WHERE seq=2").fetchone()[0]
        altered = wire.decode(event1)
        altered["proposal"]["body"]["payload"]["request"]["body"]["target"]["commit"] = "f" * 40
        cases = [
            ("indexed identity rewritten", "UPDATE journal_events SET operation_id=? WHERE seq=1", ("a" * 64,)),
            ("signed history rewritten", "UPDATE journal_events SET entry=? WHERE seq=1", (rfc8785.dumps(altered),)),
            ("deletion", "DELETE FROM journal_events WHERE seq=1", ()),
            ("reordering", "UPDATE journal_events SET entry=? WHERE seq=1", (event2,)),
            ("predecessor", "UPDATE journal_events SET previous_hash=? WHERE seq=2", ("a" * 64,)),
            ("gap", "UPDATE journal_events SET seq=3 WHERE seq=2", ()),
            ("bad head", "UPDATE journal_head SET head=?", ("a" * 64,)),
            ("truncation", "UPDATE journal_events SET entry=substr(entry,1,20) WHERE seq=1", ()),
            ("duplicate event", "UPDATE journal_events SET entry=? WHERE seq=1", (event2,)),
        ]
        for index, (name, sql, params) in enumerate(cases):
            path = self.root / f"tampered-{index}.sqlite"
            path.write_bytes(original)
            db = replace(self.db, path=path)
            self.alter(sql, params, db)
            with self.subTest(name=name), self.assertRaises((ValueError, sqlite3.DatabaseError)):
                db.recover()
        self.assertEqual(self.db.recover().sequence, 2)

    def test_missing_corrupt_or_wrong_catalog_cannot_reinitialize(self):
        missing = replace(self.db, path=self.root / "missing.sqlite")
        with self.assertRaises(sqlite3.Error):
            missing.recover()
        self.assertFalse(missing.path.exists())
        missing.path.write_bytes(b"corrupt database file")
        with self.assertRaises(sqlite3.Error):
            missing.recover()
        self.assertEqual(missing.path.read_bytes(), b"corrupt database file")
        with self.assertRaisesRegex(ValueError, "head or policy catalog"):
            replace(self.db, policies=(self.policy,)).recover()
        with self.assertRaises(FileExistsError):
            self.db.initialize()

    def test_old_valid_database_restore_characterizes_absent_rollback_anchor(self):
        old = self.db.path.read_bytes()
        raw = self.proposal()
        receipt = self.consume(raw)
        self.db.path.write_bytes(old)
        self.assertIsNone(self.db.lookup(receipt["proposal_digest"]))
        self.assertEqual(self.consume(raw)["status"], "consumed")

    def child(self, stage, raw, db):
        pins = {name: (item.role, item.principal, item.public.public_bytes(Encoding.DER, PublicFormat.SubjectPublicKeyInfo).hex())
                for name, item in self.policy.enrollments.items()}
        path = self.root / (stage + ".json")
        path.write_text(json.dumps({"pins": pins, "target": self.demo.target, "db": str(db.path),
                                    "time": [self.now.earliest, self.now.latest], "proposal": raw.hex()}), encoding="utf-8")
        return subprocess.run([sys.executable, "-B", "-c", CRASH_CHILD, stage, str(path)],
                              cwd=Path(__file__).resolve().parent, capture_output=True, timeout=20)

    def test_crash_boundaries_and_lost_acknowledgement(self):
        boundaries = (("before", 80, False), ("during", 81, False), ("before_commit", 82, False),
                      ("after_commit", 83, True), ("before_delivery", 84, True), ("reopen", 85, True))
        for stage, code, committed in boundaries:
            with self.subTest(stage=stage):
                db = self.new_db(stage + ".sqlite", (self.policy,))
                raw = self.proposal(db=db)
                digest = wire.object_hash("proposal-envelope", wire.decode(raw)).hex()
                if stage == "reopen":
                    self.consume(raw, db)
                result = self.child(stage, raw, db)
                self.assertEqual(result.returncode, code, result.stderr.decode(errors="replace"))
                self.assertEqual(result.stdout, b"")
                reopened = replace(db)
                self.assertEqual(reopened.recover().sequence, int(committed))
                if committed:
                    self.assertFalse(reopened.lookup(digest)["execution_allowed"])
                    with self.assertRaisesRegex(ValueError, "supplied head"):
                        self.consume(raw, reopened)
                else:
                    self.assertIsNone(reopened.lookup(digest))
                    self.assertEqual(self.consume(raw, reopened)["status"], "consumed")
