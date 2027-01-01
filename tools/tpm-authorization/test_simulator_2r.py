"""Disposable simulator qualification. Only the client uses the real TPM key."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, closing
from copy import deepcopy
from datetime import datetime, timedelta, timezone
from hashlib import sha256
from ipaddress import ip_address
import multiprocessing
import os
from pathlib import Path
import sqlite3
import tempfile
from threading import Barrier
import unittest

import rfc8785
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, utils
from cryptography.x509.oid import NameOID

import test_phase3 as vectors
from phase3 import client, wire
from phase3.policy import Enrollment, Policy, TimeWindow
from phase3.simulator.protocol import Trust, canonical, digest, history
from phase3.simulator.services import Broker, Journal
from phase3.simulator.store import Store
from phase3.simulator.transport import RemoteError, rpc, serve, tls_context
from phase3.simulator.vault import Vault


PEERS = ("requester-1", "requester-2", "authority", "journal", "broker", "custody")
SERVERS = ("primary", "custody", "journal", "broker")


def fixture_tls(root):
    """Ephemeral transport keys for the local TLS harness, never TPM key material."""
    now = datetime.now(timezone.utc)
    ca_key = ec.generate_private_key(ec.SECP256R1())
    ca_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "2R disposable fixture CA")])

    def builder(subject, key):
        return (x509.CertificateBuilder().subject_name(subject).issuer_name(ca_name).public_key(key.public_key())
                .serial_number(x509.random_serial_number()).not_valid_before(now - timedelta(minutes=5))
                .not_valid_after(now + timedelta(hours=1)))

    ca = builder(ca_name, ca_key).add_extension(x509.BasicConstraints(ca=True, path_length=0), True).sign(ca_key, hashes.SHA256())
    directory = Path(tempfile.mkdtemp(prefix="tls-", dir=root))
    ca_pem = directory / "ca.pem"
    ca_pem.write_bytes(ca.public_bytes(serialization.Encoding.PEM))
    identities = {}
    for name in set(PEERS) | set(SERVERS):
        key = ec.generate_private_key(ec.SECP256R1())
        subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, name)])
        cert = (builder(subject, key).add_extension(x509.SubjectAlternativeName([x509.IPAddress(ip_address("127.0.0.1"))]), False)
                .sign(ca_key, hashes.SHA256()))
        crt, pem = directory / (name + ".crt"), directory / (name + ".key")
        crt.write_bytes(cert.public_bytes(serialization.Encoding.PEM))
        pem.write_bytes(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
                                         serialization.NoEncryption()))
        identities[name] = (sha256(cert.public_bytes(serialization.Encoding.DER)).hexdigest(), crt, pem)
    return ca_pem, identities


class Lab:
    def __init__(self, root, policies, clock, key_material=None, *, create=True):
        self.stack, self.endpoints = ExitStack(), {}
        self.clock, self.fail, self.on_transition = clock, None, lambda _: None
        self.keys = (key_material if key_material is not None else
                     {role: ec.generate_private_key(ec.SECP256R1()) for role in ("primary", "custody", "broker")})
        self.trust = Trust(policies, tuple((role, role + "-fixture", key.public_key()) for role, key in self.keys.items()))
        ca, identity = fixture_tls(root)
        self.clients = {name: tls_context(ca, identity[name][1], identity[name][2], server=False) for name in PEERS}
        self.servers = {name: tls_context(ca, identity[name][1], identity[name][2], server=True) for name in SERVERS}
        self.fingerprints = {name: value[0] for name, value in identity.items()}
        self.stores = {name: Store(root / (name + ".sqlite"), name + "/" + self.trust.binding, projection=name == "journal")
                       for name in SERVERS}
        if create:
            for store in self.stores.values():
                store.create()

    def call(self, user, service):
        return lambda route, value: rpc(self.endpoints[service], self.clients[user], route, value)

    def signer(self, role):
        def sign(digest_bytes):
            der = self.keys[role].sign(digest_bytes, ec.ECDSA(utils.Prehashed(hashes.SHA256())))
            return b"".join(part.to_bytes(32, "big") for part in utils.decode_dss_signature(der))
        return sign

    def fault(self, marker):
        self.on_transition(marker)
        if self.fail == marker:
            self.fail = None
            raise OSError("injected lost acknowledgement at " + marker)

    def start(self):
        t, s, c = self.trust, self.stores, self.call
        primary = Vault(t, "primary", s["primary"], self.signer("primary"), self.clock,
                        custody=c("custody", "custody"), fault=self.fault)
        custody = Vault(t, "custody", s["custody"], self.signer("custody"), self.clock,
                        primary=c("custody", "primary"), fault=self.fault)
        journal = Journal(t, s["journal"], c("journal", "primary"), c("journal", "custody"), self.clock, fault=self.fault)
        broker = Broker(t, s["broker"], c("broker", "primary"), c("broker", "custody"), c("broker", "journal"),
                        self.signer("broker"), self.clock, fault=self.fault)
        peers = {self.fingerprints[name]: name for name in PEERS}
        for name, service in (("primary", primary), ("custody", custody), ("journal", journal), ("broker", broker)):
            port = self.stack.enter_context(serve(self.servers[name], peers, service.dispatch))
            self.endpoints[name] = port, self.fingerprints[name]
        return self

    def close(self):
        self.stack.close()


def crash_worker(root, target, descriptor, proposal, key_scalars, marker, code, now):
    """A Windows-spawned fixture process, terminated without SQLite cleanup."""
    enrollments = {key_id: Enrollment(role, principal, serialization.load_der_public_key(der))
                   for key_id, (role, principal, der) in descriptor.items()}
    policies = tuple(Policy("offline-demo", "0000000000000001", "a-service", "w-service", item, enrollments)
                     for item in target)
    test_keys = {role: ec.derive_private_key(scalar, ec.SECP256R1()) for role, scalar in key_scalars.items()}
    lab = Lab(Path(root), policies, lambda: TimeWindow(*now), test_keys, create=False)

    def crash(stage):
        if stage == marker:
            os._exit(code)

    lab.fault = crash
    lab.start()
    try:
        proof = lab.call("requester-1", "broker")("prepare", {"proposal": proposal})
        lab.call("requester-1", "journal")("submit", {"prepare": proof})
        lab.call("requester-1", "broker")("receipt", {"attempt": proof["body"]["attempt"]})
    finally:
        lab.close()
    raise AssertionError("crash boundary was not reached")


@unittest.skipUnless(os.name == "nt", "requires Windows and the provisioned TPM test key")
class LocalSimulatorTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        vectors.Phase3Validation.setUpClass()

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.demo = vectors.Phase3Validation()
        self.demo.setUp()
        public = ec.generate_private_key(ec.SECP256R1()).public_key()
        enrollment = self.demo.enrollments | {"second-client": Enrollment("client", "requester-2", public)}
        self.policy = self.demo.policy(enrollments=enrollment)
        self.other = self.demo.policy(target=deepcopy(self.demo.target) | {"commit": "2" * 40}, enrollments=enrollment)
        self.now = self.demo.time
        self.lab = Lab(self.root, (self.policy, self.other), lambda: self.now).start()
        self.addCleanup(self.lab.close)

    def slots(self, name="primary"):
        from phase3.simulator.vault import read_view
        return read_view(self.lab.call("broker", name), self.lab.trust, name)

    def proposal(self, policy=None, nonce="e" * 64, manifest_nonce=None):
        demo, policy = self.demo, self.policy if policy is None else policy
        snapshot, _, _ = history(self.lab.trust, self.slots())
        context = dict(policy.context)
        challenge = demo.signed("challenge", demo.challenge_body | context | {
            "operation_id": policy.operation_id, "approved_target_hash": policy.target_hash, "challenge_nonce": nonce}, "authority")
        request = wire.decode(client.sign_request(policy, "requester-1", challenge, demo.time))
        if manifest_nonce is not None:
            request = wire.decode(demo.signed("request", request["body"] | {"manifest_nonce": manifest_nonce}, "client"))
        approval = demo.signed("operator_approval", demo.approval_body | context | {
            "operation_id": policy.operation_id, "request_hash": wire.object_hash("request-envelope", request).hex()}, "operator")
        proposal = demo.signed("journal_proposal", context | {"seq": f"{snapshot.sequence + 1:016x}",
            "previous_entry_hash": snapshot.head, "event_type": "CONSUME", "operation_id": policy.operation_id,
            "payload": {"challenge": wire.decode(challenge), "request": request, "approval": wire.decode(approval)}}, "authority")
        return wire.decode(proposal)

    def prepare(self, policy=None, nonce="e" * 64, manifest_nonce=None):
        return self.broker("prepare", {"proposal": self.proposal(policy, nonce, manifest_nonce)})

    def broker(self, route, value, peer="requester-1"):
        return self.lab.call(peer, "broker")(route, value)

    def submit(self, preparation, peer="requester-1"):
        return self.lab.call(peer, "journal")("submit", {"prepare": preparation})

    def update(self, service, sql, args=()):
        with closing(sqlite3.connect(self.lab.stores[service].path)) as db, db:
            db.execute(sql, args)

    def test_concurrent_competing_slots_one_winner_and_explicit_loser_reproposal(self):
        first, second = self.prepare(), self.prepare(self.other, "f" * 64)
        barrier = Barrier(2, timeout=10)
        def compete(proof):
            barrier.wait()
            try:
                return self.lab.call("journal", "primary")("append", proof)["status"]
            except RemoteError as error:
                return str(error)
        with ThreadPoolExecutor(max_workers=2) as pool:
            outcomes = list(pool.map(compete, (first, second)))
        self.assertEqual(outcomes.count("spent"), 1)
        self.assertEqual(len(self.slots()), 1)
        self.assertEqual(self.slots("custody"), [])
        self.lab.call("requester-1", "journal")("recover", {})
        winner = self.slots()[0]["event"]["body"]["prepare"]["body"]["attempt"]
        losing_policy = self.other if winner == first["body"]["attempt"] else self.policy
        self.assertEqual(self.submit(self.prepare(losing_policy, "1" * 64))["status"], "IN_WINDOW")
        self.assertEqual(len(self.slots()), 2)
        print("2R mirrored concurrency: one winner for the shared slot, loser re-proposed and consumed at slot 2")

    def test_duplicate_operation_and_nonce_rejected(self):
        self.submit(self.prepare(manifest_nonce="a" * 64))
        cases = ((self.policy, "1" * 64, None, "operation already recorded"),
                 (self.other, "e" * 64, None, "replayed challenge nonce"),
                 (self.other, "1" * 64, "a" * 64, "replayed manifest nonce"))
        for policy, nonce, manifest, message in cases:
            with self.subTest(message=message), self.assertRaisesRegex(RemoteError, message):
                self.prepare(policy, nonce, manifest)

    def test_lost_primary_ack_and_custody_unavailable_recover_same_attempt(self):
        proof = self.prepare()
        attempt = proof["body"]["attempt"]
        self.lab.fail = "primary-event"
        with self.assertRaisesRegex(RemoteError, "primary-event"):
            self.submit(proof)
        self.assertIsNone(self.slots()[0]["decision"])
        with self.assertRaisesRegex(RemoteError, "unconfirmed"):
            self.broker("receipt", {"attempt": attempt})
        # A primary observation exists, but an unreachable custody endpoint prevents progress.
        endpoint = self.lab.endpoints.pop("custody")
        self.lab.endpoints["custody"] = (0, endpoint[1])
        try:
            with self.assertRaises(RemoteError):
                self.submit(proof)
        finally:
            self.lab.endpoints["custody"] = endpoint
        self.assertEqual(self.submit(proof)["attempt"], attempt)
        self.assertEqual(self.slots(), self.slots("custody"))
        self.assertEqual(len(self.slots()), 1)

    def test_old_projection_restore_recovers_without_new_consumption(self):
        projection = self.lab.stores["journal"].path
        old = projection.read_bytes()
        proof = self.prepare()
        self.submit(proof)
        projection.write_bytes(old)
        with self.assertRaisesRegex(RemoteError, "projection not confirmed"):
            self.broker("receipt", {"attempt": proof["body"]["attempt"]})
        self.assertEqual(self.submit(proof)["status"], "IN_WINDOW")
        self.assertEqual(len(self.slots()), 1)

    def test_older_primary_and_divergent_custody_block(self):
        primary = self.lab.stores["primary"].path
        old = primary.read_bytes()
        self.submit(self.prepare())
        live = primary.read_bytes()
        primary.write_bytes(old)
        with self.assertRaisesRegex(RemoteError, "diverges"):
            self.lab.call("requester-1", "journal")("recover", {})
        primary.write_bytes(live)
        # Construct a separately valid history from the same genesis and signer pins.
        isolated = self.root / "fork"
        isolated.mkdir()
        with closing(sqlite3.connect(self.lab.stores["custody"].path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM objects").fetchone(), (2,))
        initial_lab = self.lab
        fork = Lab(isolated, (self.policy, self.other), lambda: self.now, initial_lab.keys).start()
        try:
            self.lab = fork
            self.submit(self.prepare(self.other, "f" * 64))
            fork_data = fork.stores["custody"].path.read_bytes()
        finally:
            fork.close()
            self.lab = initial_lab
        self.lab.stores["custody"].path.write_bytes(fork_data)
        self.assertNotEqual(self.slots(), self.slots("custody"))
        with self.assertRaisesRegex(RemoteError, "divergent custody"):
            self.lab.call("requester-1", "journal")("recover", {})

    def test_altered_metadata_rehashed_projection_and_forged_receipt(self):
        proof = self.prepare()
        attempt = proof["body"]["attempt"]
        self.submit(proof)
        receipt = self.broker("receipt", {"attempt": attempt})
        self.assertTrue(self.broker("verify", receipt)["verified"])
        forged = deepcopy(receipt)
        forged["body"]["verification"]["observed"]["latest"] += 1
        with self.assertRaisesRegex(RemoteError, "invalid simulator signature"):
            self.broker("verify", forged)
        history_bytes = self.slots()
        event = history_bytes[0]["event"]
        event["body"]["time"]["latest"] += 1
        history_bytes[0]["decision"]["body"]["event"] = digest("event-record", event)
        self.update("journal", "UPDATE projection SET history=?", (rfc8785.dumps(history_bytes),))
        with self.assertRaisesRegex(RemoteError, "invalid simulator signature"):
            self.broker("receipt", {"attempt": attempt})
        self.update("primary", "UPDATE objects SET value=? WHERE name LIKE 'event/%'", (rfc8785.dumps(event),))
        with self.assertRaisesRegex(RemoteError, "invalid simulator signature"):
            self.slots()

    def test_signing_enrollment_substitution_and_stale_observation_rejected(self):
        proof = self.prepare()
        self.submit(proof)
        signed = self.broker("receipt", {"attempt": proof["body"]["attempt"]})
        other = ec.generate_private_key(ec.SECP256R1())
        substituted = Trust(self.lab.trust.policies, tuple((role, key_id, other.public_key() if role == "broker" else key)
                                                           for role, key_id, key in self.lab.trust.enrollments))
        forged = deepcopy(signed)
        der = other.sign(wire.object_hash("2r/receipt", forged["body"]), ec.ECDSA(utils.Prehashed(hashes.SHA256())))
        forged["signature"] = wire.signature_text(b"".join(i.to_bytes(32, "big") for i in utils.decode_dss_signature(der)))
        with self.assertRaisesRegex(RemoteError, "invalid simulator signature"):
            self.broker("verify", forged)
        with self.assertRaisesRegex(ValueError, "trust binding"):
            substituted.open("receipt", signed)
        with self.assertRaises(AttributeError):
            self.lab.trust.binding = substituted.binding
        with self.assertRaises(TypeError):
            self.lab.trust.by_role["broker"] = substituted.by_role["broker"]
        nonce = "a" * 64
        observation = self.lab.call("broker", "primary")("observe", {"nonce": nonce})
        from phase3.simulator.vault import read_view
        with self.assertRaisesRegex(ValueError, "stale vault observation"):
            read_view(lambda *_: observation, self.lab.trust, "primary")

    def test_delayed_append_observation_spends_without_positive_receipt(self):
        proof = self.prepare()
        def delay(marker):
            if marker == "primary-before-put":
                self.now = TimeWindow(self.demo.now + 100, self.demo.now + 101)
        self.lab.on_transition = delay
        self.assertEqual(self.submit(proof)["status"], "SPENT_UNCONFIRMED")
        self.assertEqual(self.slots()[0]["decision"]["body"]["status"], "SPENT_UNCONFIRMED")
        with self.assertRaisesRegex(RemoteError, "spent attempt"):
            self.broker("receipt", {"attempt": proof["body"]["attempt"]})

    def test_expired_unsent_and_ambiguous_absence_have_different_dispositions(self):
        proof = self.prepare()
        self.lab.fail = "projection-prepared"
        with self.assertRaisesRegex(RemoteError, "projection-prepared"):
            self.submit(proof)
        self.now = TimeWindow(self.demo.now + 101, self.demo.now + 102)
        self.assertEqual(self.submit(proof)["status"], "REJECTED_NOT_SENT")
        self.now = self.demo.time
        self.lab.fail = "projection-in-flight"
        with self.assertRaisesRegex(RemoteError, "projection-in-flight"):
            self.submit(proof)
        self.now = TimeWindow(self.demo.now + 101, self.demo.now + 102)
        self.assertEqual(self.submit(proof)["status"], "HOLD")
        self.assertEqual(self.slots(), [])
        with self.assertRaisesRegex(RemoteError, "no anchored attempt"):
            self.broker("receipt", {"attempt": proof["body"]["attempt"]})

    def test_authority_storage_routes_denied_and_requester_impersonation_rejected(self):
        proof = self.prepare()
        for role, route, body in (("primary", "observe", {"nonce": "1" * 64}), ("primary", "append", proof),
                                  ("custody", "sync", {})):
            with self.subTest(role=role, route=route), self.assertRaisesRegex(RemoteError, "storage access denied"):
                self.lab.call("authority", role)(route, body)
        with self.assertRaisesRegex(RemoteError, "identity mismatch"):
            self.submit(proof, "requester-2")
        with self.assertRaisesRegex(RemoteError, "authenticated peer"):
            self.broker("prepare", {"proposal": proof["body"]["proposal"]}, peer="requester-2")

    def test_process_exit_at_each_durable_transition_and_lost_receipt(self):
        initial = self.lab
        stages = (("broker-prepared", 81, 0), ("projection-prepared", 82, 0), ("projection-in-flight", 83, 0),
                  ("primary-before-put", 84, 0), ("primary-event", 85, 1), ("primary-decision", 86, 1),
                  ("custody-append", 87, 1), ("projection-confirmed", 88, 1), ("receipt-stored", 89, 1))
        descriptor = {key_id: (enrollment.role, enrollment.principal,
                               enrollment.public.public_bytes(serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo))
                      for key_id, enrollment in self.policy.enrollments.items()}
        proposal = self.proposal()
        attempt = digest("attempt", {"proposal": proposal, "requester": "requester-1"})
        for marker, code, spent in stages:
            with self.subTest(marker=marker):
                root = self.root / marker
                root.mkdir()
                created = Lab(root, (self.policy, self.other), lambda: self.now, initial.keys)
                test_scalars = {role: key.private_numbers().private_value for role, key in created.keys.items()}
                process = multiprocessing.get_context("spawn").Process(target=crash_worker, args=(
                    str(root), [canonical(p.target_bytes) for p in created.trust.policies], descriptor, proposal,
                    test_scalars, marker, code, (self.now.earliest, self.now.latest)))
                process.start()
                try:
                    process.join(20)
                    self.assertEqual(process.exitcode, code)
                finally:
                    if process.is_alive():
                        process.kill()
                        process.join(5)
                    process.close()
                reopened = Lab(root, created.trust.policies, lambda: self.now, initial.keys, create=False).start()
                self.lab = reopened
                try:
                    self.assertEqual(len(self.slots()), spent)
                    with reopened.stores["broker"].transaction() as db:
                        persisted = db.execute("SELECT value FROM objects WHERE name=?", ("receipt/" + attempt,)).fetchone()
                    self.assertEqual(bool(persisted), marker == "receipt-stored")
                    proof = self.broker("prepare", {"proposal": proposal})
                    self.assertEqual(self.submit(proof), {"attempt": attempt, "status": "IN_WINDOW", "execution_allowed": False})
                    result = self.broker("receipt", {"attempt": attempt})
                    if persisted:
                        self.assertEqual(rfc8785.dumps(result), persisted[0])
                    self.assertEqual(self.broker("receipt", {"attempt": attempt}), result)
                    self.assertEqual(len(self.slots()), 1)
                    print(f"2R crash {marker}: exit={code}, primary_before_recovery={spent}, receipt_after_recovery=verified")
                    self.assertTrue(self.broker("verify", result)["verified"])
                finally:
                    reopened.close()
                    self.lab = initial
