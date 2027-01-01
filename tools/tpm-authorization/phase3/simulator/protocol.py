"""Pinned simulator roles, signed records, and independent history validation."""

from dataclasses import dataclass, field
import base64
import json
from types import MappingProxyType

import rfc8785
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import ec, utils

from authorize import hex_string, keys, public_identity, require
from ..policy import Policy, Snapshot, TimeWindow
from ..wire import object_hash, signature_text
from ..witness import verify_proposal
from .store import LIMIT

MAX_EVENTS = 16
ROLES = {"primary": "primary", "custody": "custody", "prepare": "broker", "event": "primary",
         "decision": "primary", "receipt": "broker"}


def canonical(raw):
    require(isinstance(raw, bytes) and len(raw) <= LIMIT, "invalid simulator message size")

    def pairs(items):
        result = dict(items)
        require(len(result) == len(items), "duplicate JSON member")
        return result

    obj = json.loads(raw.decode("utf-8"), object_pairs_hook=pairs)
    require(rfc8785.dumps(obj) == raw, "noncanonical simulator message")
    return obj


def digest(kind, body):
    return object_hash("2r/" + kind, body).hex()


@dataclass(frozen=True, slots=True)
class Trust:
    policies: tuple[Policy, ...]
    # Enrollment is (role, immutable key ID, independently pinned public key).
    enrollments: tuple
    catalog: MappingProxyType = field(init=False, repr=False)
    by_role: MappingProxyType = field(init=False, repr=False)
    binding: str = field(init=False)
    genesis: str = field(init=False)

    def __post_init__(self):
        policies = tuple(self.policies)
        require(bool(policies) and all(type(p) is Policy for p in policies), "invalid simulator policies")
        scope = lambda p: (p.context["journal_id"], p.context["epoch"], p.authority_id, p.witness_id)
        require(all(scope(p) == scope(policies[0]) for p in policies), "mixed journal policy scope")
        catalog = {p.context["policy_hash"]: p for p in policies}
        require(len(catalog) == len(policies), "duplicate simulator policy")
        enrollments = tuple(tuple(entry) for entry in self.enrollments)
        by_role = {role: (key_id, key) for role, key_id, key in enrollments}
        require(set(by_role) == {"primary", "custody", "broker"} and len(enrollments) == 3,
                "invalid simulator signing roles")
        pins = {role: {"key_id": key_id, "spki": public_identity(key)} for role, (key_id, key) in by_role.items()}
        m1 = {public_identity(item.public) for p in policies for item in p.enrollments.values()}
        require(len({pin["key_id"] for pin in pins.values()}) == 3
                and len({pin["spki"] for pin in pins.values()} - m1) == 3, "overlapping signing identities")
        binding = digest("trust", {"policies": sorted(catalog), "pins": pins})
        object.__setattr__(self, "policies", policies)
        object.__setattr__(self, "enrollments", enrollments)
        object.__setattr__(self, "catalog", MappingProxyType(catalog))
        object.__setattr__(self, "by_role", MappingProxyType(by_role))
        object.__setattr__(self, "binding", binding)
        object.__setattr__(self, "genesis", digest("genesis", {"trust": binding}))

    def sign(self, kind, body, role, signer):
        require(ROLES[kind] == role, "wrong signing role")
        envelope = {"key_id": self.by_role[role][0], "body": body,
                    "signature": signature_text(signer(object_hash("2r/" + kind, body)))}
        self.open(kind, envelope)
        return envelope

    def open(self, kind, envelope):
        keys(envelope, "key_id body signature")
        key_id, public = self.by_role[ROLES[kind]]
        body, encoded = envelope["body"], envelope["signature"]
        require(envelope["key_id"] == key_id and isinstance(body, dict) and body.get("trust") == self.binding,
                "wrong signer enrollment or trust binding")
        require(isinstance(encoded, str) and len(encoded) == 86 and encoded.isascii(), "invalid simulator signature encoding")
        raw = base64.urlsafe_b64decode(encoded + "==")
        require(signature_text(raw) == encoded, "noncanonical simulator signature encoding")
        r, s = (int.from_bytes(raw[i:i + 32], "big") for i in (0, 32))
        try:
            public.verify(utils.encode_dss_signature(r, s), object_hash("2r/" + kind, body),
                          ec.ECDSA(utils.Prehashed(hashes.SHA256())))
        except InvalidSignature:
            raise ValueError("invalid simulator signature") from None
        return body


def clock_body(window):
    require(type(window) is TimeWindow, "untrusted time source")
    return {"earliest": window.earliest, "latest": window.latest}


def time_from(body):
    keys(body, "earliest latest")
    return TimeWindow(**body)


def proposal_check(trust, proposal, requester, snapshot, now):
    keys(proposal, "body key_id signature")
    body = proposal["body"]
    require(isinstance(body, dict) and hex_string(body.get("policy_hash"), 64), "invalid proposal policy")
    policy = trust.catalog.get(body["policy_hash"])
    require(policy is not None, "proposal outside pinned policy")
    operation = verify_proposal(policy, snapshot, now, policy.authority_id, requester, proposal)
    return body, operation


def prepared_check(trust, prepare, snapshot, predecessor):
    body = trust.open("prepare", prepare)
    keys(body, "trust predecessor requester attempt proposal time")
    require(body["predecessor"] == predecessor, "wrong finalized disposition predecessor")
    require(body["attempt"] == digest("attempt", {"proposal": body["proposal"], "requester": body["requester"]}),
            "invalid attempt identity")
    proposal_check(trust, body["proposal"], body["requester"], snapshot, time_from(body["time"]))
    return body


def window_check(proposal, window):
    payload = proposal["body"]["payload"]
    for name, duration in (("challenge", 120), ("request", 600), ("approval", 600)):
        window.check(payload[name]["body"], duration, name)


def expiry(proposal):
    return min(part["body"]["expires_at"] for part in proposal["body"]["payload"].values())


def history(trust, slots):
    """Verify a full prefix. Return the next validation view and in-flight status."""
    require(isinstance(slots, list) and len(slots) <= MAX_EVENTS, "invalid vault history size")
    head, predecessor = trust.genesis, trust.genesis
    operations, challenges, manifests, attempts = set(), set(), set(), set()
    pending = False
    last_time = 0
    for index, slot in enumerate(slots):
        require(not pending, "event after unresolved predecessor")
        keys(slot, "event decision")
        event = trust.open("event", slot["event"])
        keys(event, "trust prepare time")
        snapshot = Snapshot(index, head, frozenset(challenges), frozenset(manifests), frozenset(operations))
        prepared = prepared_check(trust, event["prepare"], snapshot, predecessor)
        now = time_from(event["time"])
        require(now.earliest >= max(last_time, time_from(prepared["time"]).earliest), "vault clock regressed")
        body, operation = proposal_check(trust, prepared["proposal"], prepared["requester"], snapshot, now)
        require(prepared["attempt"] not in attempts, "duplicate attempt")
        operations.add(operation)
        attempts.add(prepared["attempt"])
        challenges.add(body["payload"]["challenge"]["body"]["challenge_nonce"])
        manifests.add(body["payload"]["request"]["body"]["manifest_nonce"])
        head = digest("event-record", slot["event"])
        pending = slot["decision"] is None
        if not pending:
            decision = trust.open("decision", slot["decision"])
            keys(decision, "trust event status observed")
            require(decision["event"] == head, "decision does not bind event")
            observed = time_from(decision["observed"])
            require(observed.earliest >= now.earliest and observed.latest >= now.latest, "observation predates append check")
            if decision["status"] == "IN_WINDOW":
                window_check(prepared["proposal"], observed)
            else:
                require(decision["status"] == "SPENT_UNCONFIRMED" and observed.latest >= expiry(prepared["proposal"]),
                        "invalid spent disposition")
            last_time = observed.earliest
            predecessor = digest("decision-record", slot["decision"])
    return Snapshot(len(slots), head, frozenset(challenges), frozenset(manifests), frozenset(operations)), predecessor, pending


def find_attempt(slots, attempt):
    return next((slot for slot in slots if slot["event"]["body"]["prepare"]["body"]["attempt"] == attempt), None)
