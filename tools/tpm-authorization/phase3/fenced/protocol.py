"""Custody-signed fences, grants, and observations in a new protocol domain."""

from dataclasses import dataclass, field
from types import MappingProxyType
import base64

from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import ec, utils

from authorize import hex_string, keys, require
from ..policy import Snapshot
from ..wire import SAFE_INT, object_hash, signature_text
from ..simulator.protocol import MAX_EVENTS, Trust as BaseTrust, expiry, proposal_check, time_from, window_check

ROLES = MappingProxyType({"primary-view": "primary", "custody-view": "custody", "event": "primary",
                          "prepare": "broker", "receipt": "broker", "fence": "custody",
                          "grant": "custody", "observation": "custody"})


def digest(kind, obj):
    return object_hash("2s/" + kind, obj).hex()


@dataclass(frozen=True, slots=True)
class Trust:
    base: BaseTrust
    binding: str = field(init=False)
    genesis: str = field(init=False)

    def __post_init__(self):
        binding = digest("trust", {"policy_and_roles": self.base.binding})
        object.__setattr__(self, "binding", binding)
        object.__setattr__(self, "genesis", digest("genesis", {"trust": binding}))

    @property
    def catalog(self):
        return self.base.catalog

    def sign(self, kind, body, role, signer):
        require(ROLES[kind] == role, "wrong 2S signing role")
        env = {"body": body, "key_id": self.base.by_role[role][0],
               "signature": signature_text(signer(object_hash("2s/" + kind, body)))}
        self.open(kind, env)
        return env

    def open(self, kind, env):
        keys(env, "body key_id signature")
        key_id, public = self.base.by_role[ROLES[kind]]
        body, encoded = env["body"], env["signature"]
        require(isinstance(body, dict) and body.get("trust") == self.binding and env["key_id"] == key_id,
                "wrong 2S signer or enrollment")
        require(isinstance(encoded, str) and len(encoded) == 86 and encoded.isascii(), "invalid 2S signature encoding")
        raw = base64.urlsafe_b64decode(encoded + "==")
        require(signature_text(raw) == encoded, "noncanonical 2S signature encoding")
        r, s = (int.from_bytes(raw[i:i + 32], "big") for i in (0, 32))
        try:
            public.verify(utils.encode_dss_signature(r, s), object_hash("2s/" + kind, body),
                          ec.ECDSA(utils.Prehashed(hashes.SHA256())))
        except InvalidSignature:
            raise ValueError("invalid 2S signature") from None
        return body


def attempt_id(proposal, requester):
    return digest("attempt", {"proposal": proposal, "requester": requester})


def check_prepare(trust, prepared, snapshot, previous):
    body = trust.open("prepare", prepared)
    keys(body, "trust previous attempt requester proposal time")
    require(body["previous"] == previous and body["attempt"] == attempt_id(body["proposal"], body["requester"]),
            "wrong prepared predecessor or attempt")
    proposal_check(trust, body["proposal"], body["requester"], snapshot, time_from(body["time"]))
    return body


def check_event(trust, event, snapshot, previous):
    body = trust.open("event", event)
    keys(body, "trust prepare")
    prepared = check_prepare(trust, body["prepare"], snapshot, previous)
    proposal = prepared["proposal"]["body"]
    return {"sequence": proposal["seq"], "event_hash": digest("event-record", event),
            "attempt": prepared["attempt"], "expiry": expiry(prepared["proposal"])}


def checked_fence(trust, record, snapshot, previous):
    fence = trust.open("fence", record)
    keys(fence, "trust identity event time")
    require(fence["identity"] == check_event(trust, fence["event"], snapshot, previous), "fence event mismatch")
    window_check(fence["event"]["body"]["prepare"]["body"]["proposal"], time_from(fence["time"]))
    return fence


def progresses(current, previous):
    return current.earliest >= previous.earliest and current.latest >= previous.latest


def elapsed_seconds(elapsed_ns):
    return (elapsed_ns + 999_999_999) // 1_000_000_000


def checked_grant(trust, envelope, fence_envelope, fence):
    grant = trust.open("grant", envelope)
    keys(grant, "trust fence_hash identity time")
    require(grant["fence_hash"] == digest("fence-record", fence_envelope) and grant["identity"] == fence["identity"],
            "grant fence mismatch")
    window = time_from(grant["time"])
    require(progresses(window, time_from(fence["time"])), "custody time regressed at grant")
    window_check(fence["event"]["body"]["prepare"]["body"]["proposal"], window)
    return grant


def checked_observation(trust, observation, grant_envelope, grant, fence):
    observed = trust.open("observation", observation)
    keys(observed, "trust grant_hash identity time elapsed_ns status")
    require(observed["grant_hash"] == digest("grant-record", grant_envelope) and observed["identity"] == fence["identity"],
            "observation does not identify the committed event")
    window = time_from(observed["time"])
    floor = time_from(grant["time"])
    require(progresses(window, floor), "custody time regressed in observation")
    elapsed = observed["elapsed_ns"]
    require(elapsed is None or type(elapsed) is int and 0 <= elapsed <= SAFE_INT, "invalid custody elapsed time")
    if observed["status"] == "IN_WINDOW":
        require(elapsed is not None and window.latest >= floor.latest + elapsed_seconds(elapsed),
                "missing custody monotonic observation evidence")
        window_check(fence["event"]["body"]["prepare"]["body"]["proposal"], window)
    else:
        require(observed["status"] == "SPENT_UNCONFIRMED", "invalid custody disposition")
    return observed


def history(trust, slots):
    require(isinstance(slots, list) and len(slots) <= MAX_EVENTS, "invalid 2S history size")
    head = previous = trust.genesis
    floor = None
    challenges, manifests, operations = set(), set(), set()
    for index, slot in enumerate(slots):
        keys(slot, "fence grant observation")
        snapshot = Snapshot(index, head, frozenset(challenges), frozenset(manifests), frozenset(operations))
        fence = checked_fence(trust, slot["fence"], snapshot, previous)
        require(floor is None or progresses(time_from(fence["time"]), floor), "custody time floor regressed")
        grant = checked_grant(trust, slot["grant"], slot["fence"], fence)
        observed = checked_observation(trust, slot["observation"], slot["grant"], grant, fence)
        floor = time_from(observed["time"])
        proposal = fence["event"]["body"]["prepare"]["body"]["proposal"]["body"]
        operations.add(proposal["operation_id"])
        challenges.add(proposal["payload"]["challenge"]["body"]["challenge_nonce"])
        manifests.add(proposal["payload"]["request"]["body"]["manifest_nonce"])
        head = fence["identity"]["event_hash"]
        previous = digest("observation-record", slot["observation"])
    return Snapshot(len(slots), head, frozenset(challenges), frozenset(manifests), frozenset(operations)), previous, floor


def events_for(slots):
    return [slot["fence"]["body"]["event"] for slot in slots]


def find(slots, attempt):
    require(hex_string(attempt, 64), "invalid attempt identity")
    return next((slot for slot in slots if slot["fence"]["body"]["identity"]["attempt"] == attempt), None)
