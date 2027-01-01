"""Primary fixed slots and independent, create-only custody replication."""

import secrets
import rfc8785

from authorize import hex_string, keys, require
from .protocol import (MAX_EVENTS, canonical, clock_body, digest, expiry, find_attempt, history, prepared_check,
                       proposal_check, time_from)
from .store import create_object


def slots_from(db, trust):
    rows = db.execute("SELECT name, value FROM objects ORDER BY name LIMIT ?", (MAX_EVENTS * 2 + 1,)).fetchall()
    require(len(rows) <= MAX_EVENTS * 2, "vault object capacity exceeded")
    objects = dict(rows)
    slots = []
    for index in range(1, MAX_EVENTS + 1):
        event = objects.pop(f"event/{index:016x}", None)
        decision = objects.pop(f"decision/{index:016x}", None)
        if event is None:
            require(decision is None, "decision without event")
            break
        slots.append({"event": canonical(event), "decision": None if decision is None else canonical(decision)})
    require(not objects, "unexpected object or vault sequence gap")
    history(trust, slots)
    return slots


def read_view(call, trust, role):
    nonce = secrets.token_hex(32)
    body = trust.open(role, call("observe", {"nonce": nonce}))
    keys(body, "trust nonce slots")
    require(body["nonce"] == nonce, "stale vault observation")
    history(trust, body["slots"])
    return body["slots"]


def finalized(slots):
    return slots[:-1] if slots and slots[-1]["decision"] is None else slots


class Vault:
    def __init__(self, trust, role, store, signer, clock, *, primary=None, custody=None, fault=lambda _: None):
        require(role in ("primary", "custody"), "invalid vault role")
        self.trust, self.role, self.store, self.signer, self.clock = trust, role, store, signer, clock
        self.primary, self.custody, self.fault = primary, custody, fault

    def dispatch(self, peer, route, request):
        if route == "observe":
            require(peer in {"journal", "broker", "custody"}, "vault storage access denied")
            keys(request, "nonce")
            require(hex_string(request["nonce"], 64), "invalid observation nonce")
            with self.store.transaction() as db:
                slots = slots_from(db, self.trust)
            return self.trust.sign(self.role, {"trust": self.trust.binding, "nonce": request["nonce"], "slots": slots},
                                   self.role, self.signer)
        require(peer == "journal", "vault storage access denied")
        if self.role == "primary" and route == "append":
            return self.append(request)
        if self.role == "primary" and route == "settle":
            keys(request, "")
            return self.settle()
        if self.role == "custody" and route == "sync":
            keys(request, "")
            return self.sync()
        raise ValueError("unsupported vault route")

    def append(self, prepare):
        require(len(rfc8785.dumps(prepare)) <= 65536, "prepared object exceeds cap")
        candidate = self.trust.open("prepare", prepare)
        keys(candidate, "trust predecessor requester attempt proposal time")
        with self.store.transaction(write=True) as db:
            slots = slots_from(db, self.trust)
            prior = find_attempt(slots, candidate["attempt"])
            if prior is not None:
                require(prior["event"]["body"]["prepare"] == prepare, "conflicting prepared bytes")
                return {"status": "already_spent"}
            snapshot, predecessor, pending = history(self.trust, slots)
            require(not pending and snapshot.sequence < MAX_EVENTS, "primary predecessor unresolved or full")
            require(read_view(self.custody, self.trust, "custody") == slots,
                    "custody has not confirmed the predecessor")
            prepared_check(self.trust, prepare, snapshot, predecessor)
            now = self.clock()
            proposal_check(self.trust, candidate["proposal"], candidate["requester"], snapshot, now)
            event = self.trust.sign("event", {"trust": self.trust.binding, "prepare": prepare, "time": clock_body(now)},
                                    self.role, self.signer)
            history(self.trust, slots + [{"event": event, "decision": None}])
            self.fault("primary-before-put")
            create_object(db, f"event/{snapshot.sequence + 1:016x}", event)
        self.fault("primary-event")
        return {"status": "spent"}

    def settle(self):
        with self.store.transaction(write=True) as db:
            slots = slots_from(db, self.trust)
            if not slots or slots[-1]["decision"] is not None:
                return {"status": "already_settled"}
            slot = slots[-1]
            event = slot["event"]["body"]
            observation = self.clock()
            previous = time_from(event["time"])
            require(observation.earliest >= previous.earliest and observation.latest >= previous.latest,
                    "anchor time uncertain after append")
            status = ("SPENT_UNCONFIRMED" if observation.latest >= expiry(event["prepare"]["body"]["proposal"])
                      else "IN_WINDOW")
            decision = self.trust.sign("decision", {"trust": self.trust.binding, "event": digest("event-record", slot["event"]),
                                                    "status": status, "observed": clock_body(observation)}, self.role, self.signer)
            slot["decision"] = decision
            history(self.trust, slots)
            create_object(db, f"decision/{len(slots):016x}", decision)
        self.fault("primary-decision")
        return {"status": status}

    def sync(self):
        upstream = finalized(read_view(self.primary, self.trust, "primary"))
        with self.store.transaction(write=True) as db:
            local = slots_from(db, self.trust)
            if len(local) > len(upstream):
                # Primary may have advanced since the authenticated snapshot was read.
                raise ValueError("custody ahead of primary observation")
            require(local == upstream[:len(local)], "divergent custody history")
            for index, slot in enumerate(upstream[len(local):], len(local) + 1):
                for kind in ("event", "decision"):
                    create_object(db, f"{kind}/{index:016x}", slot[kind])
        if len(local) != len(upstream):
            self.fault("custody-append")
        return {"status": "mirrored"}
