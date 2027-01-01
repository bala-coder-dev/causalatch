"""Synthetic service identities. The request signer uses the real Windows test key."""

import base64
from copy import deepcopy
from dataclasses import replace
import json
import os
import unittest

import rfc8785
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, utils

import authorize as phase2
from cng import KEY_ID, PlatformKey
from phase3 import authority, client, witness, wire
from phase3.policy import Enrollment, Policy, Snapshot, TimeWindow


class WireInterop(unittest.TestCase):
    def test_node_openssl_canonical_approval_vector(self):
        # Captured from Node v26.13.1 / OpenSSL 3.5.9 using sorted ASCII keys
        # and crypto.sign('sha256', framed_bytes, {dsaEncoding:'ieee-p1363'}).
        canonical = (b'{"approver_id":"operator-1","decision":"approve","epoch":"0000000000000001",'
                     b'"expires_at":1700000060,"issued_at":1700000000,"journal_id":"fixture",'
                     b'"operation_id":"' + b"c" * 64 + b'","policy_hash":"' + b"a" * 64
                     + b'","request_hash":"' + b"b" * 64 + b'","requester_id":"client-1","version":1}')
        public = serialization.load_der_public_key(base64.b64decode(
            "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEFjfpSdHuxoJg98mSyVjsCtlu5cVo59i3vd+A+JyhOPQm"
            "BVXOgWzHruh6B30dZxe40JMrE00NL1Mqnr31CtLEUw=="))
        signature = "e05BCwsD2rUG2mcvgmYER5hB6uEi9LP1kKByirjTnWgE0GEDclLegOka6CD0ZkyoWJUNhVz7OC83aBT77qn3aQ"
        body = wire.decode(canonical)
        self.assertEqual(wire.object_hash("operator_approval", body).hex(),
                         "2a419b00c36c440a8a9e7527f1ddccccc9ff3c75faf0880f77d0a9fe14f1227f")
        envelope = {"body": body, "key_id": "vector-key", "signature": signature}
        self.assertEqual(wire.verify_envelope("operator_approval", envelope, {
            "vector-key": Enrollment("operator", "operator-1", public)}), (body, "operator-1"))


@unittest.skipUnless(os.name == "nt", "requires Windows and the provisioned TPM test key")
class Phase3Validation(unittest.TestCase):
    now = 1_700_000_000

    @classmethod
    def setUpClass(cls):
        with PlatformKey() as key:
            cls.client_public = key.public_key
        # These keys simulate the remote roles in tests. They never sign the client request.
        cls.signers = {name: ec.generate_private_key(ec.SECP256R1()) for name in ("authority", "operator")}
        cls.enrollments = {"a-key": Enrollment("authority", "a-service", cls.signers["authority"].public_key()),
                           "op-key": Enrollment("operator", "operator-1", cls.signers["operator"].public_key()),
                           KEY_ID: Enrollment("client", "requester-1", cls.client_public)}

    def setUp(self):
        self.target = {"repository": phase2.REPOSITORY, "commit": "1" * 40, "action": "stage3-campaign",
                       "workflow": {"path": "synthetic/workflow.yml", "sha256": "a" * 64},
                       "benchmark_configuration": {"path": "synthetic/settings.json", "sha256": "b" * 64},
                       "fixtures": [{"path": "synthetic/fixture.txt", "sha256": "c" * 64}]}
        self.authority_policy = self.policy()
        self.witness_policy = self.policy()
        self.view = Snapshot(7, "d" * 64)
        self.time = TimeWindow(self.now, self.now + 1)
        self.base = dict(self.authority_policy.context)
        self.challenge_body = self.base | {"authority_id": "a-service", "witness_id": "w-service",
            "requester_id": "requester-1", "operation_id": self.authority_policy.operation_id,
            "approved_target_hash": self.authority_policy.target_hash, "challenge_nonce": "e" * 64,
            "issued_at": self.now - 1, "expires_at": self.now + 100}
        self.challenge = self.signed("challenge", self.challenge_body, "authority")
        self.request = client.sign_request(self.authority_policy, "requester-1", self.challenge, self.time)
        self.approval_body = self.base | {"request_hash": wire.object_hash("request-envelope", wire.decode(self.request)).hex(),
            "operation_id": self.authority_policy.operation_id, "requester_id": "requester-1",
            "approver_id": "operator-1", "decision": "approve", "issued_at": self.now, "expires_at": self.now + 95}
        self.approval = self.signed("operator_approval", self.approval_body, "operator")

    def policy(self, target=None, epoch="0000000000000001", enrollments=None):
        return Policy("offline-demo", epoch, "a-service", "w-service", deepcopy(self.target if target is None else target),
                      dict(self.enrollments if enrollments is None else enrollments))

    def signed(self, kind, body, signer, domain=None):
        digest = wire.object_hash(domain or kind, body)
        if signer == "client":
            with PlatformKey() as key:
                raw = key.sign_sha256(digest)
            key_id = KEY_ID
        else:
            der = self.signers[signer].sign(digest, ec.ECDSA(utils.Prehashed(hashes.SHA256())))
            raw = b"".join(part.to_bytes(32, "big") for part in utils.decode_dss_signature(der))
            key_id = {"authority": "a-key", "operator": "op-key"}[signer]
        return wire.signed_envelope(kind, body, key_id, raw)

    def package(self, **overrides):
        return {"challenge": wire.decode(self.challenge), "request": wire.decode(self.request),
                "approval": wire.decode(self.approval)} | overrides

    def proposal(self, payload=None, **overrides):
        proposal = self.base | {"seq": "0000000000000008", "previous_entry_hash": self.view.head,
            "event_type": "CONSUME", "operation_id": self.authority_policy.operation_id,
            "payload": self.package() if payload is None else payload} | overrides
        return self.signed("journal_proposal", proposal, "authority")

    def check_authority(self, **overrides):
        params = dict(policy=self.authority_policy, snapshot=self.view, time=self.time, requester_peer="requester-1",
                      challenge=self.challenge, request=self.request, approval=self.approval) | overrides
        return authority.validate(**params)

    def check_witness(self, **overrides):
        params = dict(policy=self.witness_policy, snapshot=self.view, time=self.time, authority_peer="a-service",
                      requester_peer="requester-1", proposal=self.proposal()) | overrides
        return witness.validate(**params)

    def rejected(self, report, reason):
        self.assertEqual(report["status"], "rejected")
        self.assertIn(reason, report["reason"])
        self.assertIs(report["consumption_committed"], False)
        self.assertIs(report["execution_allowed"], False)

    def test_separate_validators_accept_real_tpm_signature_without_consuming(self):
        self.assertIsNot(self.authority_policy, self.witness_policy)
        for report in (self.check_authority(), self.check_witness()):
            self.assertEqual(report["status"], "validated")
            self.assertEqual(report["operation_id"], self.authority_policy.operation_id)
            self.assertIs(report["consumption_committed"], False)
            self.assertIs(report["execution_allowed"], False)
            self.assertEqual(json.loads(json.dumps(report)), report)

    def test_policy_and_enrollments_are_immutable(self):
        target, enrollments = deepcopy(self.target), dict(self.enrollments)
        policy = Policy("offline-demo", "0000000000000001", "a-service", "w-service", target, enrollments)
        for name in ("authority_id", "witness_id", "target_bytes", "target_hash", "operation_id", "enrollments", "context"):
            with self.subTest(name=name), self.assertRaises(AttributeError):
                setattr(policy, name, None)
        for name in ("version", "journal_id", "epoch", "policy_hash"):
            with self.subTest(name=name), self.assertRaises(TypeError):
                policy.context[name] = "changed"
        with self.assertRaises(TypeError):
            policy.enrollments[KEY_ID] = enrollments["a-key"]
        for name in ("role", "principal", "public"):
            with self.subTest(enrollment=name), self.assertRaises(AttributeError):
                setattr(policy.enrollments[KEY_ID], name, None)
        with self.assertRaisesRegex(ValueError, "already initialized"):
            policy.__init__("offline-demo", "0000000000000002", "a-service", "w-service", target, enrollments)
        target["workflow"]["sha256"] = "0" * 64
        enrollments.clear()
        self.assertEqual(policy.context, self.authority_policy.context)
        self.assertEqual(policy.target_bytes, self.authority_policy.target_bytes)
        self.assertEqual(policy.enrollments, self.authority_policy.enrollments)
        self.assertEqual(self.check_authority(policy=policy)["status"], "validated")

    def test_modified_manifest(self):
        request = wire.decode(self.request)
        request["body"]["target"]["commit"] = "2" * 40
        self.rejected(self.check_authority(request=rfc8785.dumps(request)), "invalid signature")
        self.rejected(self.check_witness(proposal=self.proposal(self.package(request=request))), "invalid signature")

    def test_wrong_signature_domain(self):
        request = self.signed("request", wire.decode(self.request)["body"], "client", domain="challenge")
        self.rejected(self.check_authority(request=request), "invalid signature")

    def test_wrong_key_role(self):
        request = self.signed("request", wire.decode(self.request)["body"], "authority")
        self.rejected(self.check_authority(request=request), "key not enrolled for message role")

    def test_unknown_fields_and_duplicate_members_and_noncanonical_json(self):
        envelope = wire.decode(self.request)
        envelope["body"]["unknown"] = True
        cases = ((rfc8785.dumps(envelope), "unexpected JSON fields"),
                 (self.request.replace(b'"version":1', b'"version":1,"version":1'), "duplicate JSON member"),
                 (self.request + b"\n", "noncanonical JSON"))
        for raw, reason in cases:
            with self.subTest(reason=reason):
                self.rejected(self.check_authority(request=raw), reason)

    def test_expired_challenge_and_untrusted_time(self):
        self.rejected(self.check_authority(time=TimeWindow(self.now + 100, self.now + 101)), "expired or not yet valid challenge")
        with self.assertRaisesRegex(ValueError, "untrusted time"):
            TimeWindow(self.now, self.now + 3)

    def test_wrong_authority_or_witness_identity(self):
        for field, reason in (("authority_id", "wrong authority identity"), ("witness_id", "wrong witness identity")):
            with self.subTest(field=field):
                challenge = self.signed("challenge", self.challenge_body | {field: "foreign"}, "authority")
                self.rejected(self.check_authority(challenge=challenge), reason)
        self.rejected(self.check_witness(authority_peer="foreign"), "authenticated peer")

    def test_stale_epoch(self):
        newer = self.policy(epoch="0000000000000002")
        self.rejected(self.check_authority(policy=newer), "wrong epoch")
        self.rejected(self.check_witness(policy=newer), "wrong epoch")
        self.assertEqual(newer.operation_id, self.authority_policy.operation_id)

    def test_requester_impersonation(self):
        self.rejected(self.check_authority(requester_peer="impersonator"), "authenticated peer")
        request = self.signed("request", wire.decode(self.request)["body"] | {"requester_id": "impersonator"}, "client")
        self.rejected(self.check_authority(request=request), "requester identity")

    def test_self_approval(self):
        enrollments = self.enrollments | {"op-key": replace(self.enrollments["op-key"], principal="requester-1")}
        with self.assertRaisesRegex(ValueError, "conflicting roles"):
            self.policy(enrollments=enrollments)
        approval = self.signed("operator_approval", self.approval_body | {"approver_id": "requester-1"}, "operator")
        self.rejected(self.check_authority(approval=approval), "approval signer identity mismatch")

    def test_valid_tpm_signature_without_approval_rejected_by_both(self):
        self.rejected(self.check_authority(approval=None), "independent operator approval required")
        self.rejected(self.check_witness(proposal=self.proposal(self.package(approval=None))), "independent operator approval required")

    def test_approval_must_match_request_and_be_current(self):
        for changes, reason in (({"request_hash": "0" * 64}, "approval does not bind"),
                                ({"expires_at": self.now + 1}, "expired or not yet valid operator approval")):
            with self.subTest(reason=reason):
                approval = self.signed("operator_approval", self.approval_body | changes, "operator")
                self.rejected(self.check_authority(approval=approval), reason)
                self.rejected(self.check_witness(proposal=self.proposal(self.package(approval=wire.decode(approval)))), reason)

    def test_authority_signed_arbitrary_proposal_rejected_under_witness_policy(self):
        arbitrary = deepcopy(self.target)
        arbitrary["commit"] = "f" * 40
        request = self.signed("request", wire.decode(self.request)["body"] | {"target": arbitrary}, "client")
        approval = self.signed("operator_approval", self.approval_body | {
            "request_hash": wire.object_hash("request-envelope", wire.decode(request)).hex()}, "operator")
        payload = self.package(request=wire.decode(request), approval=wire.decode(approval))
        self.rejected(self.check_witness(proposal=self.proposal(payload)), "request target differs from approved policy")
        self.assertEqual(self.check_authority()["status"], "validated")
        self.rejected(self.check_witness(policy=self.policy(target=arbitrary)), "wrong policy_hash")

    def test_replayed_nonce_against_independently_supplied_view(self):
        seen = replace(self.view, manifest_nonces=frozenset({wire.decode(self.request)["body"]["manifest_nonce"]}))
        self.rejected(self.check_witness(snapshot=seen), "replayed manifest nonce")
        seen = replace(self.view, challenge_nonces=frozenset({self.challenge_body["challenge_nonce"]}))
        self.rejected(self.check_authority(snapshot=seen), "replayed challenge nonce")
        self.assertEqual(self.check_authority()["status"], "validated")

    def test_conflicting_operation_and_predecessor(self):
        self.rejected(self.check_witness(proposal=self.proposal(operation_id="f" * 64)), "conflicting proposal")
        self.rejected(self.check_witness(proposal=self.proposal(previous_entry_hash="f" * 64)), "supplied head")
        seen = replace(self.view, operations=frozenset({self.authority_policy.operation_id}))
        self.rejected(self.check_witness(snapshot=seen), "operation already recorded")

    def test_phase2_manifest_downgrade_rejected(self):
        with PlatformKey() as key:
            old = phase2.sign({"test": "synthetic"}, key, self.now, 60)
        self.rejected(self.check_authority(request=old), "unexpected JSON fields")
        self.rejected(self.check_witness(proposal=self.proposal(self.package(request=wire.decode(old)))), "unexpected JSON fields")

    def test_invalid_signature_encoding(self):
        request = wire.decode(self.request)
        alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
        signature = request["signature"]
        alias = signature[:-1] + alphabet[alphabet.index(signature[-1]) + 1]
        for invalid in (signature + "=", signature[:-1], alias, "!" + signature[1:]):
            self.rejected(self.check_authority(request=rfc8785.dumps(request | {"signature": invalid})), "signature encoding")
