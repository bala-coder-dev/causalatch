"""Canonical wire objects and role-specific signature verification."""

import base64
from hashlib import sha256
from pathlib import PureWindowsPath
import re

import rfc8785
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import ec, utils

from authorize import PATH, REPOSITORY, hex_string, keys, parse, public_identity, require

DOMAIN = "CausaLatch/Phase3/"
VERSION = 1
SAFE_INT = (1 << 53) - 1
ROLES = {"challenge": "authority", "request": "client", "operator_approval": "operator",
         "journal_proposal": "authority"}
FIELDS = {
    "challenge": "version journal_id epoch policy_hash authority_id witness_id requester_id operation_id "
                 "approved_target_hash challenge_nonce issued_at expires_at",
    "request": "version journal_id epoch policy_hash challenge_hash requester_id client_key_id operation_id "
               "manifest_nonce target issued_at expires_at",
    "operator_approval": "version journal_id epoch policy_hash request_hash operation_id requester_id "
                         "approver_id decision issued_at expires_at",
    "journal_proposal": "version journal_id epoch policy_hash seq previous_entry_hash event_type operation_id payload",
}
ID_FIELDS = {"journal_id", "authority_id", "witness_id", "requester_id", "client_key_id", "approver_id"}
HASH_FIELDS = {"policy_hash", "operation_id", "approved_target_hash", "challenge_nonce", "challenge_hash",
               "manifest_nonce", "request_hash", "previous_entry_hash"}


def identifier(value):
    return isinstance(value, str) and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,79}", value) is not None


def timestamp(value):
    return type(value) is int and 0 < value <= SAFE_INT


def object_hash(kind, obj):
    domain = (DOMAIN + kind + "/v1").encode("ascii") + b"\0"
    return sha256(domain + rfc8785.dumps(obj)).digest()


def decode(raw):
    require(isinstance(raw, bytes), "wire message must be bytes")
    obj = parse(raw)
    require(rfc8785.dumps(obj) == raw, "noncanonical JSON")
    return obj


def validate_target(target):
    keys(target, "repository commit action workflow benchmark_configuration fixtures")
    require(target["repository"] == REPOSITORY and hex_string(target["commit"], 40)
            and target["action"] == "stage3-campaign", "invalid repository, commit or action")
    fixtures = target["fixtures"]
    require(isinstance(fixtures, list) and 1 <= len(fixtures) <= 64, "invalid fixture list")
    paths = []
    for item in [target["workflow"], target["benchmark_configuration"], *fixtures]:
        keys(item, "path sha256")
        path = item["path"]
        require(isinstance(path, str) and len(path) <= 240 and PATH.fullmatch(path)
                and not any(part in (".", "..") or part.endswith(".") or PureWindowsPath(part).is_reserved()
                            for part in path.split("/")), "invalid target path")
        require(hex_string(item["sha256"], 64), "invalid input hash")
        paths.append(path)
    require(len({p.lower() for p in paths}) == len(paths), "duplicate target path")
    require(paths[2:] == sorted(paths[2:]), "fixtures must be ordered by path")


def validate_body(kind, body):
    keys(body, FIELDS[kind])
    require(type(body["version"]) is int and body["version"] == VERSION, "unsupported Phase 3 protocol version")
    for field in body.keys() & ID_FIELDS:
        require(identifier(body[field]), f"invalid {field}")
    for field in body.keys() & HASH_FIELDS:
        require(hex_string(body[field], 64), f"invalid {field}")
    for field in body.keys() & {"epoch", "seq"}:
        require(hex_string(body[field], 16) and int(body[field], 16) > 0, f"invalid {field}")
    for field in body.keys() & {"issued_at", "expires_at"}:
        require(timestamp(body[field]), f"invalid {field}")
    if kind == "request":
        validate_target(body["target"])
    elif kind == "operator_approval":
        require(body["decision"] == "approve", "operator approval required")
    elif kind == "journal_proposal":
        require(body["event_type"] == "CONSUME", "unsupported proposal event")
        keys(body["payload"], "challenge request approval")


def signature_text(signature):
    require(len(signature) == 64, "invalid signature length")
    return base64.urlsafe_b64encode(signature).rstrip(b"=").decode("ascii")


def signed_envelope(kind, body, key_id, signature):
    validate_body(kind, body)
    require(identifier(key_id), "invalid key ID")
    return rfc8785.dumps({"body": body, "key_id": key_id, "signature": signature_text(signature)})


def verify_envelope(kind, envelope, enrollments):
    keys(envelope, "body key_id signature")
    body, key_id, encoded = (envelope[field] for field in ("body", "key_id", "signature"))
    validate_body(kind, body)
    require(identifier(key_id), "invalid key ID")
    enrollment = enrollments.get(key_id)
    require(enrollment is not None and enrollment.role == ROLES[kind], "key not enrolled for message role")
    public_identity(enrollment.public)
    require(isinstance(encoded, str) and re.fullmatch(r"[A-Za-z0-9_-]{86}", encoded), "invalid signature encoding")
    raw = base64.urlsafe_b64decode(encoded + "==")
    require(signature_text(raw) == encoded, "noncanonical signature encoding")
    r, s = (int.from_bytes(raw[offset:offset + 32], "big") for offset in (0, 32))
    try:
        enrollment.public.verify(utils.encode_dss_signature(r, s), object_hash(kind, body),
                                 ec.ECDSA(utils.Prehashed(hashes.SHA256())))
    except InvalidSignature:
        raise ValueError("invalid signature") from None
    return body, enrollment.principal
