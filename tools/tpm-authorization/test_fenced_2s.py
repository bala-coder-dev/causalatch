"""Independent custody regressions against disposable Windows loopback services."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, closing
from copy import deepcopy
import multiprocessing
import os
from pathlib import Path
import sqlite3
import tempfile
from threading import Barrier
import unittest

import rfc8785
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, utils

import test_phase3 as fixtures
from test_simulator_2r import Lab as TLSLab, PEERS, fixture_tls
from phase3 import client, wire
from phase3.policy import Enrollment, Policy, TimeWindow
from phase3.fenced import protocol
from phase3.fenced.services import Broker, Journal
from phase3.fenced.vaults import Custody, Primary, read
from phase3.simulator.protocol import Trust as BaseTrust, canonical
from phase3.simulator.store import Store
from phase3.simulator.transport import RemoteError, serve, tls_context


class FencedLab(TLSLab):
    def __init__(self, root, policies, keys, clock, ticks, *, create=False, fault=lambda _: None):
        self.stack, self.endpoints = ExitStack(), {}
        self.keys, self.clock, self.ticks, self.fault = keys, clock, ticks, fault
        self.trust = protocol.Trust(BaseTrust(policies, tuple((k, k + "-test", v.public_key()) for k, v in keys.items())))
        ca, identity = fixture_tls(root)
        self.peers = (*PEERS, "primary")
        self.clients = {n: tls_context(ca, identity[n][1], identity[n][2], server=False) for n in self.peers}
        self.servers = {n: tls_context(ca, identity[n][1], identity[n][2], server=True)
                        for n in ("primary", "custody", "journal", "broker")}
        self.fingerprints = {n: entry[0] for n, entry in identity.items()}
        self.stores = {n: Store(root / (n + ".sqlite"), "2s/" + n + "/" + self.trust.binding, projection=n == "journal")
                       for n in self.servers}
        if create:
            for store in self.stores.values():
                store.create()

    def start(self):
        t, s, call = self.trust, self.stores, self.call
        fault = lambda marker: self.fault(marker)
        primary = Primary(t, s["primary"], self.signer("primary"), call("primary", "custody"), fault=fault)
        custody = Custody(t, s["custody"], self.signer("custody"), call("custody", "primary"), self.clock,
                          monotonic=self.ticks, fault=fault)
        journal = Journal(t, s["journal"], call("journal", "primary"), call("journal", "custody"), fault=fault)
        broker = Broker(t, s["broker"], call("broker", "primary"), call("broker", "custody"), call("broker", "journal"),
                        self.clock, self.signer("broker"), fault=fault)
        peers = {self.fingerprints[name]: name for name in self.peers}
        for name, service in (("primary", primary), ("custody", custody), ("journal", journal), ("broker", broker)):
            self.endpoints[name] = (self.stack.enter_context(serve(self.servers[name], peers, service.dispatch)), self.fingerprints[name])
        return self


def crash_worker(root, targets, pins, scalars, proposal, marker, code):
    enrollments = {name: Enrollment(role, principal, serialization.load_der_public_key(der))
                   for name, (role, principal, der) in pins.items()}
    policies = tuple(Policy("offline-demo", "0000000000000001", "a-service", "w-service", t, enrollments) for t in targets)
    keys = {role: ec.derive_private_key(value, ec.SECP256R1()) for role, value in scalars.items()}
    now = TimeWindow(1700000000, 1700000001)

    def fault(stage):
        nonlocal now
        if marker == "primary-commit" and stage == "primary-before-write":
            # The parent restarts at the earlier clock. The event was written late.
            now = TimeWindow(1700000100, 1700000101)
        if stage == marker:
            os._exit(code)

    lab = FencedLab(Path(root), policies, keys, lambda: now, lambda: 0, fault=fault).start()
    try:
        broker = lab.call("requester-1", "broker")
        proof = broker("prepare", {"proposal": proposal})
        lab.call("requester-1", "journal")("submit", {"prepare": proof})
        broker("receipt", {"attempt": proof["body"]["attempt"]})
    finally:
        lab.close()
    raise AssertionError("fault boundary not reached")


@unittest.skipUnless(os.name == "nt", "requires Windows and the provisioned TPM test key")
class FencedSimulatorTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        fixtures.Phase3Validation.setUpClass()

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.demo = fixtures.Phase3Validation()
        self.demo.setUp()
        self.policies = (self.demo.witness_policy, self.demo.policy(target=self.demo.target | {"commit": "2" * 40}))
        self.keys = {r: ec.generate_private_key(ec.SECP256R1()) for r in ("primary", "custody", "broker")}
        self.now, self.ticks = self.demo.time, 0
        self.lab = self.make_lab(self.root, create=True)
        self.addCleanup(lambda: self.lab.close())

    def make_lab(self, root, **options):
        return FencedLab(root, self.policies, self.keys, lambda: self.now, lambda: self.ticks, **options).start()

    def view(self, role):
        return read(self.lab.call("broker", role), self.lab.trust, role)

    def broker(self, route, data):
        return self.lab.call("requester-1", "broker")(route, data)

    def journal(self, route, data):
        return self.lab.call("requester-1", "journal")(route, data)

    def submit(self, proof):
        return self.journal("submit", {"prepare": proof})

    def proposal(self, which=0, nonce="e" * 64):
        policy, demo = self.policies[which], self.demo
        snapshot, _, _ = protocol.history(self.lab.trust, self.view("custody")["slots"])
        base = dict(policy.context)
        challenge = demo.signed("challenge", demo.challenge_body | base | {"operation_id": policy.operation_id,
            "approved_target_hash": policy.target_hash, "challenge_nonce": nonce}, "authority")
        request = wire.decode(client.sign_request(policy, "requester-1", challenge, demo.time))
        approval = demo.signed("operator_approval", demo.approval_body | base | {"operation_id": policy.operation_id,
            "request_hash": wire.object_hash("request-envelope", request).hex()}, "operator")
        return wire.decode(demo.signed("journal_proposal", base | {"seq": f"{snapshot.sequence + 1:016x}",
            "previous_entry_hash": snapshot.head, "event_type": "CONSUME", "operation_id": policy.operation_id,
            "payload": {"challenge": wire.decode(challenge), "request": request, "approval": wire.decode(approval)}}, "authority"))

    def prepare(self, which=0, nonce="e" * 64):
        return self.broker("prepare", {"proposal": self.proposal(which, nonce)})

    def interrupt(self, marker, prepared, *, action=lambda: None):
        def fault(at):
            if at == marker:
                action()
                raise OSError("injected " + marker)
        self.lab.fault = fault
        try:
            with self.assertRaisesRegex(RemoteError, marker):
                self.submit(prepared)
        finally:
            self.lab.fault = lambda _: None

    def update(self, role, sql, values=()):
        with closing(sqlite3.connect(self.lab.stores[role].path)) as db, db:
            db.execute(sql, values)

    def test_unmirrored_primary_only_rollback_does_not_recommit(self):
        primary = self.lab.stores["primary"].path
        older = primary.read_bytes()
        proof = self.prepare()
        self.interrupt("primary-commit", proof)
        event = self.view("primary")["events"][0]
        original = self.view("custody")["pending"]
        self.assertEqual(original["fence"]["body"]["identity"]["event_hash"], protocol.digest("event-record", event))
        self.assertIsNotNone(original["grant"])
        primary.write_bytes(older)
        self.assertEqual(self.submit(proof)["status"], "HOLD")
        self.assertEqual(self.view("primary")["events"], [])
        self.assertEqual(self.view("custody")["pending"], original)
        with self.assertRaisesRegex(RemoteError, "unresolved"):
            self.broker("receipt", {"attempt": proof["body"]["attempt"]})

    def test_reserved_slot_rejects_different_event_even_with_same_attempt(self):
        proof = self.prepare()
        self.interrupt("custody-fence", proof)
        envelope = self.view("primary")["draft"]
        different = self.lab.trust.sign("event", envelope["body"], "primary", self.lab.signer("primary"))
        self.assertNotEqual(protocol.digest("event-record", different), protocol.digest("event-record", envelope))
        self.update("primary", "UPDATE objects SET value=? WHERE name LIKE 'draft/%'", (rfc8785.dumps(different),))
        with self.assertRaisesRegex(RemoteError, "different event"):
            self.submit(proof)
        self.assertEqual(self.view("primary")["events"], [])

    def test_primary_signer_cannot_backdate_late_custody_observation(self):
        proof = self.prepare()
        self.interrupt("primary-commit", proof, action=lambda: setattr(self, "now", TimeWindow(self.demo.now + 100, self.demo.now + 101)))
        pending = self.view("custody")["pending"]
        forged = {"trust": self.lab.trust.binding, "identity": pending["fence"]["body"]["identity"],
                  "grant_hash": protocol.digest("grant-record", pending["grant"]), "status": "IN_WINDOW",
                  "time": pending["grant"]["body"]["time"], "elapsed_ns": 0}
        signature = self.lab.signer("primary")(wire.object_hash("2s/observation", forged))
        forged_envelope = {"key_id": self.lab.trust.base.by_role["custody"][0], "body": forged,
                           "signature": wire.signature_text(signature)}
        with self.assertRaisesRegex(ValueError, "invalid 2S signature"):
            self.lab.trust.open("observation", forged_envelope)
        # Reproduce the original storage substitution. Primary has no decision namespace in 2S.
        self.update("primary", "INSERT INTO objects VALUES (?, ?)", ("decision/0000000000000001", rfc8785.dumps(forged_envelope)))
        with self.assertRaisesRegex(RemoteError, "unexpected primary object"):
            self.submit(proof)
        self.update("primary", "DELETE FROM objects WHERE name LIKE 'decision/%'")
        self.assertEqual(self.submit(proof)["status"], "SPENT_UNCONFIRMED")
        with self.assertRaisesRegex(RemoteError, "no timely custody"):
            self.broker("receipt", {"attempt": proof["body"]["attempt"]})

    def test_late_custody_observation_and_monotonic_tick_defeat_clock_freeze(self):
        proof = self.prepare()
        def fault(stage):
            if stage == "primary-commit":
                self.ticks = 100_000_000_000
        self.lab.fault = fault
        self.assertEqual(self.submit(proof)["status"], "SPENT_UNCONFIRMED")
        self.assertEqual(self.view("custody")["slots"][0]["observation"]["body"]["status"], "SPENT_UNCONFIRMED")

    def test_late_independent_custody_clock_produces_no_positive_receipt(self):
        proof = self.prepare()
        def fault(stage):
            if stage == "primary-commit":
                self.now = TimeWindow(self.demo.now + 100, self.demo.now + 101)
        self.lab.fault = fault
        self.assertEqual(self.submit(proof)["status"], "SPENT_UNCONFIRMED")
        with self.assertRaisesRegex(RemoteError, "no timely custody"):
            self.broker("receipt", {"attempt": proof["body"]["attempt"]})

    def test_restarted_custody_does_not_reopen_expired_window(self):
        proof = self.prepare()
        self.interrupt("primary-commit", proof, action=lambda: setattr(self, "now", TimeWindow(self.demo.now + 100, self.demo.now + 101)))
        self.lab.close()
        self.now = self.demo.time
        self.lab = self.make_lab(self.root)
        self.assertEqual(self.submit(proof)["status"], "SPENT_UNCONFIRMED")
        with self.assertRaisesRegex(RemoteError, "no timely custody"):
            self.broker("receipt", {"attempt": proof["body"]["attempt"]})

    def test_concurrent_competing_reservations_select_one_signed_identity(self):
        proposals = (self.prepare(), self.prepare(1, "f" * 64))
        # Both contenders share primary's next sequence. Stop after the durable reservation.
        def freeze_first(marker):
            if marker == "custody-fence":
                raise OSError("fence committed")
        self.lab.fault = freeze_first
        barrier = Barrier(2, timeout=10)
        def submit(proof):
            barrier.wait()
            try:
                return self.lab.call("journal", "primary")("append", proof)
            except RemoteError as error:
                return str(error)
        with ThreadPoolExecutor(max_workers=2) as workers:
            results = list(workers.map(submit, proposals))
        self.assertEqual(results.count("fence committed"), 1)
        self.assertEqual(sum("different event" in r for r in results), 1)
        fence = self.view("custody")["pending"]["fence"]["body"]
        self.assertIn(fence["identity"]["attempt"], {p["body"]["attempt"] for p in proposals})
        self.assertEqual(self.view("primary")["events"], [])
        print("2S reservation race: one durable fence, one conflicting event rejected")

    def test_custody_rollback_and_divergent_primary_detected(self):
        custody = self.lab.stores["custody"].path
        original = custody.read_bytes()
        proof = self.prepare()
        self.interrupt("primary-fence-pinned", proof)
        fenced = custody.read_bytes()
        custody.write_bytes(original)
        with self.assertRaisesRegex(RemoteError, "lost or changed the pinned fence"):
            self.submit(proof)
        custody.write_bytes(fenced)
        self.assertEqual(self.submit(proof)["status"], "IN_WINDOW")
        live = custody.read_bytes()
        custody.write_bytes(original)
        with self.assertRaises(RemoteError):
            self.submit(proof)
        custody.write_bytes(live)
        keep = self.lab
        fork_root = self.root / "separately-valid-fork"
        fork_root.mkdir()
        self.lab = self.make_lab(fork_root, create=True)
        try:
            self.assertEqual(self.submit(self.prepare(1, "f" * 64))["status"], "IN_WINDOW")
            fork = self.lab.stores["primary"].path.read_bytes()
        finally:
            self.lab.close()
            self.lab = keep
        self.lab.stores["primary"].path.write_bytes(fork)
        with self.assertRaisesRegex(RemoteError, "conflicts"):
            self.journal("recover", {})

    def test_receipt_reissued_under_same_immutable_identity_and_body(self):
        broker = self.lab.stores["broker"].path
        old = broker.read_bytes()
        proof = self.prepare()
        attempt = proof["body"]["attempt"]
        self.assertEqual(self.submit(proof)["status"], "IN_WINDOW")
        signed = self.broker("receipt", {"attempt": attempt})
        self.assertEqual(self.broker("receipt", {"attempt": attempt}), signed)
        broker.write_bytes(old)
        recovered = self.broker("receipt", {"attempt": attempt})
        self.assertEqual(recovered["body"], signed["body"])
        self.assertTrue(self.broker("verify", signed)["verified"])
        self.assertTrue(self.broker("verify", recovered)["verified"])
        forged = deepcopy(recovered)
        forged["body"]["execution_allowed"] = True
        with self.assertRaisesRegex(RemoteError, "invalid 2S signature"):
            self.broker("verify", forged)
        self.assertEqual(self.submit(proof)["status"], "IN_WINDOW")
        self.assertEqual(len(self.view("primary")["events"]), 1)

    def test_real_exit_at_every_new_durable_transition(self):
        proposal = self.proposal()
        cases = (("broker-prepared", "IN_WINDOW", 0), ("primary-draft", "IN_WINDOW", 0),
                 ("custody-fence", "IN_WINDOW", 0), ("primary-fence-pinned", "IN_WINDOW", 0),
                 ("custody-grant", "HOLD", 0), ("primary-grant-pinned", "HOLD", 0),
                 ("primary-before-write", "HOLD", 0), ("primary-commit", "SPENT_UNCONFIRMED", 1),
                 ("custody-observation", "IN_WINDOW", 1), ("custody-confirmation", "IN_WINDOW", 1),
                 ("projection-confirmed", "IN_WINDOW", 1), ("receipt-stored", "IN_WINDOW", 1))
        scalars = {r: key.private_numbers().private_value for r, key in self.keys.items()}  # synthetic roles only
        pins = {k: (e.role, e.principal, e.public.public_bytes(serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo))
                for k, e in self.policies[0].enrollments.items()}
        targets = [canonical(p.target_bytes) for p in self.policies]
        initial = self.lab
        for code, (marker, expected, before) in enumerate(cases, 90):
            with self.subTest(marker=marker):
                root = self.root / marker
                root.mkdir()
                FencedLab(root, self.policies, self.keys, lambda: self.now, lambda: 0, create=True)
                child = multiprocessing.get_context("spawn").Process(target=crash_worker,
                    args=(str(root), targets, pins, scalars, proposal, marker, code))
                child.start()
                try:
                    child.join(20)
                    self.assertEqual(child.exitcode, code)
                finally:
                    if child.is_alive():
                        child.kill()
                        child.join(5)
                    child.close()
                self.lab = self.make_lab(root)
                try:
                    self.assertEqual(len(self.view("primary")["events"]), before)
                    proof = self.broker("prepare", {"proposal": proposal})
                    self.assertEqual(self.submit(proof)["status"], expected)
                    if expected == "IN_WINDOW":
                        self.assertTrue(self.broker("verify", self.broker("receipt", {"attempt": proof["body"]["attempt"]}))["verified"])
                    self.assertEqual(len(self.view("primary")["events"]), int(expected != "HOLD"))
                    print(f"2S crash {marker}: exit={code}, events_before={before}, recovery={expected}")
                finally:
                    self.lab.close()
                    self.lab = initial
