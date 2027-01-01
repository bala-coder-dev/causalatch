"""Local trust inputs and pure policy rules shared by independent validators."""

from dataclasses import dataclass
from types import MappingProxyType

import rfc8785
from cryptography.hazmat.primitives.asymmetric import ec

from authorize import hex_string, public_identity, require
from .wire import decode, identifier, object_hash, timestamp, validate_target, verify_envelope


@dataclass(frozen=True, slots=True)
class Enrollment:
    role: str
    principal: str
    public: ec.EllipticCurvePublicKey


@dataclass(frozen=True, slots=True, init=False)
class Policy:
    authority_id: str
    witness_id: str
    enrollments: MappingProxyType
    target_bytes: bytes
    target_hash: str
    operation_id: str
    context: MappingProxyType

    def __init__(self, journal_id, epoch, authority_id, witness_id, target, enrollments):
        require(not hasattr(self, "context"), "policy is already initialized")
        require(all(identifier(value) for value in (journal_id, authority_id, witness_id))
                and authority_id != witness_id, "invalid local policy identities")
        require(hex_string(epoch, 16) and int(epoch, 16) > 0, "invalid local policy epoch")
        target_bytes = rfc8785.dumps(target)
        target = decode(target_bytes)
        validate_target(target)
        enrollments = dict(enrollments)
        pins = {}
        roles = {}
        for key_id, enrollment in enrollments.items():
            require(type(enrollment) is Enrollment and identifier(key_id) and identifier(enrollment.principal)
                    and enrollment.role in ("authority", "client", "operator"), "invalid enrollment")
            require(enrollment.principal not in roles or roles[enrollment.principal] == enrollment.role,
                    "principal enrolled for conflicting roles")
            roles[enrollment.principal] = enrollment.role
            pins[key_id] = {"role": enrollment.role, "principal": enrollment.principal,
                            "spki_sha256": public_identity(enrollment.public)}
        require(len({pin["spki_sha256"] for pin in pins.values()}) == len(pins), "duplicate enrolled public key")
        require(roles.get(authority_id) == "authority" and witness_id not in roles,
                "invalid service role enrollment")
        descriptor = {"journal_id": journal_id, "epoch": epoch, "authority_id": authority_id,
                      "witness_id": witness_id, "target": target, "enrollments": pins}
        object.__setattr__(self, "authority_id", authority_id)
        object.__setattr__(self, "witness_id", witness_id)
        object.__setattr__(self, "enrollments", MappingProxyType(enrollments))
        object.__setattr__(self, "target_bytes", target_bytes)
        object.__setattr__(self, "target_hash", object_hash("target", target).hex())
        object.__setattr__(self, "operation_id", object_hash("operation", {"journal_id": journal_id, "target": target}).hex())
        object.__setattr__(self, "context", MappingProxyType({"version": 1, "journal_id": journal_id, "epoch": epoch,
                                                             "policy_hash": object_hash("policy", descriptor).hex()}))


@dataclass(frozen=True)
class TimeWindow:
    earliest: int
    latest: int

    def __post_init__(self):
        require(timestamp(self.earliest) and timestamp(self.latest)
                and 0 <= self.latest - self.earliest <= 2, "untrusted time interval")

    def check(self, body, maximum_age, kind):
        issued, expires = body["issued_at"], body["expires_at"]
        require(0 < expires - issued <= maximum_age, f"invalid {kind} lifetime")
        require(issued <= self.earliest <= self.latest < expires, f"expired or not yet valid {kind}")


@dataclass(frozen=True)
class Snapshot:
    """Trusted supplied view only. No journal or reservation in Milestone 1."""

    sequence: int
    head: str
    challenge_nonces: frozenset[str] = frozenset()
    manifest_nonces: frozenset[str] = frozenset()
    operations: frozenset[str] = frozenset()

    def __post_init__(self):
        require(type(self.sequence) is int and 0 <= self.sequence < (1 << 64) - 1
                and hex_string(self.head, 64), "invalid local snapshot head")


def context_matches(policy, body):
    for field, expected in policy.context.items():
        require(body[field] == expected, f"wrong {field}")


def validate_challenge(policy, envelope, requester_peer, time):
    body, principal = verify_envelope("challenge", envelope, policy.enrollments)
    context_matches(policy, body)
    require(principal == policy.authority_id == body["authority_id"], "wrong authority identity")
    require(body["witness_id"] == policy.witness_id, "wrong witness identity")
    require(body["requester_id"] == requester_peer, "challenge requester does not match authenticated peer")
    require(body["approved_target_hash"] == policy.target_hash and body["operation_id"] == policy.operation_id,
            "challenge target or operation identity mismatch")
    time.check(body, 120, "challenge")
    return body


def validate_request(policy, payload, requester_peer, snapshot, time):
    challenge = validate_challenge(policy, payload["challenge"], requester_peer, time)
    body, principal = verify_envelope("request", payload["request"], policy.enrollments)
    context_matches(policy, body)
    require(principal == body["requester_id"] == requester_peer
            and body["client_key_id"] == payload["request"]["key_id"], "requester identity or client key mismatch")
    require(body["challenge_hash"] == object_hash("challenge-envelope", payload["challenge"]).hex(),
            "request challenge mismatch")
    require(rfc8785.dumps(body["target"]) == policy.target_bytes, "request target differs from approved policy")
    require(body["operation_id"] == policy.operation_id, "conflicting operation identity")
    require(body["issued_at"] >= challenge["issued_at"], "request predates challenge")
    time.check(body, 600, "request")
    require(payload["approval"] is not None, "independent operator approval required")
    approval, approver = verify_envelope("operator_approval", payload["approval"], policy.enrollments)
    context_matches(policy, approval)
    require(approver == approval["approver_id"], "approval signer identity mismatch")
    require(approver != requester_peer, "requester cannot approve own request")
    require(approval["request_hash"] == object_hash("request-envelope", payload["request"]).hex()
            and approval["operation_id"] == body["operation_id"] and approval["requester_id"] == requester_peer,
            "approval does not bind this request")
    require(approval["issued_at"] >= body["issued_at"], "approval predates request")
    time.check(approval, 600, "operator approval")
    require(challenge["challenge_nonce"] not in snapshot.challenge_nonces, "replayed challenge nonce")
    require(body["manifest_nonce"] not in snapshot.manifest_nonces, "replayed manifest nonce")
    require(policy.operation_id not in snapshot.operations, "operation already recorded in supplied view")
    return policy.operation_id


def decision(validator, check):
    result = {"validator": validator, "milestone": 1, "consumption_committed": False, "execution_allowed": False}
    try:
        operation_id = check()
    except (ValueError, RecursionError) as error:
        return result | {"status": "rejected", "reason": str(error)}
    return result | {"status": "validated", "operation_id": operation_id}
