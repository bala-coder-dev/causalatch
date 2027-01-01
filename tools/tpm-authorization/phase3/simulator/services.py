"""Witness projection and a separate pinned signing broker."""

from threading import Lock

import rfc8785

from authorize import hex_string, keys, require
from .protocol import canonical, clock_body, digest, expiry, find_attempt, history, prepared_check, proposal_check, window_check
from .store import create_object
from .vault import finalized, read_view

MAX_PREPARES = 64


def agree(trust, primary, custody):
    slots = read_view(primary, trust, "primary")
    require(slots == read_view(custody, trust, "custody") and slots == finalized(slots),
            "vault histories are unconfirmed or divergent")
    return slots


def requester_allowed(trust, peer):
    require(any(item.principal == peer and item.role == "client" for p in trust.policies
                for item in p.enrollments.values()), "requester is not enrolled")


def requester_slot(slots, attempt, peer):
    require(hex_string(attempt, 64), "invalid attempt")
    slot = find_attempt(slots, attempt)
    require(slot is not None, "no anchored attempt")
    require(slot["event"]["body"]["prepare"]["body"]["requester"] == peer, "requester identity mismatch")
    return slot


class Journal:
    def __init__(self, trust, store, primary, custody, clock, *, fault=lambda _: None):
        self.trust, self.store, self.primary, self.custody, self.fault = trust, store, primary, custody, fault
        self.clock = clock
        self.lock = Lock()

    def _projection(self, db):
        rows = db.execute("SELECT id, history, pending FROM projection").fetchall()
        require(len(rows) == 1 and rows[0][0] == 1, "invalid journal projection")
        _, raw, pending = rows[0]
        slots = canonical(raw)
        history(self.trust, slots)
        require(slots == finalized(slots), "projection contains unresolved history")
        if pending is None:
            return slots, None
        pending = canonical(pending)
        keys(pending, "phase prepare")
        require(pending["phase"] in ("PREPARED", "IN_FLIGHT"), "invalid local pending state")
        self.trust.open("prepare", pending["prepare"])
        return slots, pending

    def _recover(self):
        current = read_view(self.primary, self.trust, "primary")
        with self.store.transaction() as db:
            local, _ = self._projection(db)
            require(local == finalized(current)[:len(local)], "local projection diverges from authenticated primary")
        if current != finalized(current):
            self.primary("settle", {})
        self.custody("sync", {})
        slots = agree(self.trust, self.primary, self.custody)
        with self.store.transaction(write=True) as db:
            local, pending = self._projection(db)
            require(local == slots[:len(local)], "local projection diverges from anchored history")
            if pending is not None:
                body = self.trust.open("prepare", pending["prepare"])
                slot = find_attempt(slots, body["attempt"])
                if slot is not None:
                    require(slot["event"]["body"]["prepare"] == pending["prepare"], "anchored attempt differs from local preparation")
                    pending = None
                else:
                    seq = int(body["proposal"]["body"]["seq"], 16)
                    if seq <= len(slots):
                        # A different immutable event won the slot. The candidate cannot later win it.
                        pending = None
            db.execute("UPDATE projection SET history=?, pending=? WHERE id=1",
                       (rfc8785.dumps(slots), None if pending is None else rfc8785.dumps(pending)))
        if local != slots:
            self.fault("projection-confirmed")
        return slots

    def dispatch(self, peer, route, request):
        if route == "confirmed":
            require(peer == "broker", "journal confirmation access denied")
            keys(request, "attempt head")
            slots = agree(self.trust, self.primary, self.custody)
            with self.store.transaction() as db:
                local, _ = self._projection(db)
            require(local == slots and request["head"] == digest("confirmed-history", slots)
                    and find_attempt(local, request["attempt"]) is not None, "projection not confirmed")
            return {"confirmed": True}
        requester_allowed(self.trust, peer)
        with self.lock:
            if route == "recover":
                keys(request, "")
                return {"sequence": len(self._recover()), "execution_allowed": False}
            require(route == "submit", "unsupported journal route")
            keys(request, "prepare")
            prepare = request["prepare"]
            body = self.trust.open("prepare", prepare)
            keys(body, "trust predecessor requester attempt proposal time")
            require(body["requester"] == peer, "requester identity mismatch")
            slots = self._recover()
            prior = find_attempt(slots, body["attempt"])
            if prior is None:
                snapshot, predecessor, _ = history(self.trust, slots)
                prepared_check(self.trust, prepare, snapshot, predecessor)
                with self.store.transaction(write=True) as db:
                    local, pending = self._projection(db)
                    require(local == slots and (pending is None or pending["prepare"] == prepare), "conflicting pending attempt")
                    now = self.clock()
                    clock_body(now)
                    if now.earliest >= expiry(body["proposal"]):
                        # A durable IN_FLIGHT marker means a provider write might still surface.
                        status = "HOLD" if pending and pending["phase"] == "IN_FLIGHT" else "REJECTED_NOT_SENT"
                        if status == "REJECTED_NOT_SENT" and pending:
                            db.execute("UPDATE projection SET pending=NULL WHERE id=1")
                        return {"attempt": body["attempt"], "status": status, "execution_allowed": False}
                    window_check(body["proposal"], now)
                    if pending is None:
                        db.execute("UPDATE projection SET pending=? WHERE id=1",
                                   (rfc8785.dumps({"phase": "PREPARED", "prepare": prepare}),))
                if pending is None:
                    self.fault("projection-prepared")
                if pending is None or pending["phase"] == "PREPARED":
                    with self.store.transaction(write=True) as db:
                        local, current = self._projection(db)
                        require(local == slots and current == {"phase": "PREPARED", "prepare": prepare},
                                "local prepared state changed")
                        db.execute("UPDATE projection SET pending=? WHERE id=1",
                                   (rfc8785.dumps({"phase": "IN_FLIGHT", "prepare": prepare}),))
                    self.fault("projection-in-flight")
                self.primary("append", prepare)
                slots = self._recover()
                prior = requester_slot(slots, body["attempt"], peer)
            require(prior["event"]["body"]["prepare"] == prepare, "conflicting prepared bytes")
            return {"attempt": body["attempt"], "status": prior["decision"]["body"]["status"], "execution_allowed": False}


class Broker:
    def __init__(self, trust, store, primary, custody, journal, signer, clock, *, fault=lambda _: None):
        self.trust, self.store, self.primary, self.custody, self.journal = trust, store, primary, custody, journal
        self.signer, self.clock, self.fault = signer, clock, fault

    def _prepare(self, peer, proposal):
        attempt = digest("attempt", {"proposal": proposal, "requester": peer})
        # A retry retrieves the exact previously issued proof, never a new signature for that attempt.
        name = f"prepare/{attempt}"
        with self.store.transaction(write=True) as db:
            value = db.execute("SELECT value FROM objects WHERE name=?", (name,)).fetchone()
            if value is not None:
                proof = canonical(value[0])
                body = self.trust.open("prepare", proof)
                require(body["proposal"] == proposal and body["requester"] == peer and body["attempt"] == attempt,
                        "prepared record mismatch")
                return proof
            require(db.execute("SELECT count(*) FROM objects WHERE name LIKE 'prepare/%'").fetchone()[0] < MAX_PREPARES,
                    "broker preparation capacity exhausted")
            slots = agree(self.trust, self.primary, self.custody)
            snapshot, predecessor, _ = history(self.trust, slots)
            now = self.clock()
            proposal_check(self.trust, proposal, peer, snapshot, now)
            proof = self.trust.sign("prepare", {"trust": self.trust.binding, "predecessor": predecessor,
                                                "proposal": proposal, "requester": peer, "attempt": attempt,
                                                "time": clock_body(now)}, "broker", self.signer)
            create_object(db, name, proof)
        self.fault("broker-prepared")
        return proof

    def _receipt_body(self, peer, attempt):
        slots = agree(self.trust, self.primary, self.custody)
        slot = requester_slot(slots, attempt, peer)
        require(slot["decision"]["body"]["status"] == "IN_WINDOW", "spent attempt cannot receive a positive receipt")
        confirmed = self.journal("confirmed", {"attempt": attempt, "head": digest("confirmed-history", slots)})
        require(confirmed == {"confirmed": True}, "Witness projection not confirmed")
        event = slot["event"]["body"]
        proposal = event["prepare"]["body"]["proposal"]
        body = proposal["body"]
        return {"trust": self.trust.binding, "journal_id": body["journal_id"], "epoch": body["epoch"],
                "sequence": body["seq"], "predecessor": body["previous_entry_hash"],
                "event_hash": digest("event-record", slot["event"]), "decision_hash": digest("decision-record", slot["decision"]),
                "operation_id": body["operation_id"], "attempt": attempt, "requester": peer,
                "policy_hash": body["policy_hash"], "proposal_hash": digest("proposal", proposal),
                "verification": {"pre_write": event["time"], "observed": slot["decision"]["body"]["observed"]},
                "status": "consumed", "execution_allowed": False}

    def dispatch(self, peer, route, request):
        requester_allowed(self.trust, peer)
        if route == "prepare":
            keys(request, "proposal")
            return self._prepare(peer, request["proposal"])
        if route == "verify":
            body = self.trust.open("receipt", request)
            require(body.get("requester") == peer, "receipt requester mismatch")
            require(body == self._receipt_body(peer, body.get("attempt")), "receipt differs from the live anchor")
            return {"verified": True, "execution_allowed": False}
        require(route == "receipt", "unsupported broker route")
        keys(request, "attempt")
        body = self._receipt_body(peer, request["attempt"])
        name = f"receipt/{body['attempt']}"
        with self.store.transaction(write=True) as db:
            value = db.execute("SELECT value FROM objects WHERE name=?", (name,)).fetchone()
            if value is None:
                receipt = self.trust.sign("receipt", body, "broker", self.signer)
                create_object(db, name, receipt)
            else:
                receipt = canonical(value[0])
                require(self.trust.open("receipt", receipt) == body, "stored receipt differs from the live anchor")
        self.fault("receipt-stored")
        return receipt
