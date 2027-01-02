"""Identity-bound projection and immutable receipt bodies for the fenced protocol."""

from threading import Lock
import rfc8785

from authorize import keys, require
from ..simulator.protocol import canonical, clock_body, proposal_check
from ..simulator.store import create_object
from .protocol import attempt_id, digest, events_for, find, history
from .vaults import read


def requester_allowed(trust, peer):
    require(any(e.principal == peer and e.role == "client" for p in trust.catalog.values() for e in p.enrollments.values()),
            "requester is not enrolled")


def agreed(trust, primary, custody, *, allow_pending=False):
    p = read(primary, trust, "primary")
    c = read(custody, trust, "custody")
    require(p["events"] == events_for(c["slots"]), "primary and custody confirmed histories disagree")
    require(allow_pending or c["pending"] is None, "custody slot unresolved")
    return p, c


class Journal:
    def __init__(self, trust, store, primary, custody, *, fault=lambda _: None):
        self.trust, self.store, self.primary, self.custody, self.fault = trust, store, primary, custody, fault
        self.lock = Lock()

    def _local(self, db):
        rows = db.execute("SELECT id, history, pending FROM projection").fetchall()
        require(len(rows) == 1 and rows[0][0] == 1 and rows[0][2] is None, "invalid 2S projection schema state")
        slots = canonical(rows[0][1])
        history(self.trust, slots)
        return slots

    def _reconcile(self, route, data):
        custody = read(self.custody, self.trust, "custody")
        with self.store.transaction() as db:
            local = self._local(db)
        require(local == custody["slots"][:len(local)], "projection diverges from custody history")
        reply = self.custody(route, data)
        _, live = agreed(self.trust, self.primary, self.custody, allow_pending=True)
        slots = live["slots"]
        with self.store.transaction(write=True) as db:
            local = self._local(db)
            require(local == slots[:len(local)], "projection diverges from confirmed history")
            changed = local != slots
            if changed:
                db.execute("UPDATE projection SET history=? WHERE id=1", (rfc8785.dumps(slots),))
        if changed:
            self.fault("projection-confirmed")
        return slots, reply["status"]

    def dispatch(self, peer, route, request):
        if route == "confirmed":
            require(peer == "broker", "journal confirmation access denied")
            keys(request, "attempt head")
            _, c = agreed(self.trust, self.primary, self.custody)
            with self.store.transaction() as db:
                local = self._local(db)
            require(local == c["slots"] and request["head"] == digest("confirmed-history", local)
                    and find(local, request["attempt"]) is not None, "projection not confirmed")
            return {"confirmed": True}
        requester_allowed(self.trust, peer)
        with self.lock:
            if route == "recover":
                keys(request, "")
                slots, status = self._reconcile("recover", {})
                return {"sequence": len(slots), "status": status, "execution_allowed": False}
            require(route == "submit", "unsupported 2S journal route")
            keys(request, "prepare")
            prepare = request["prepare"]
            body = self.trust.open("prepare", prepare)
            keys(body, "trust previous attempt requester proposal time")
            require(body["requester"] == peer and body["attempt"] == attempt_id(body["proposal"], peer), "requester identity mismatch")
            slots, _ = self._reconcile("recover", {})
            past = find(slots, body["attempt"])
            if past is None:
                reply = self.primary("append", prepare)
                if reply["status"] == "HOLD":
                    return {"status": "HOLD", "attempt": body["attempt"], "execution_allowed": False}
                if reply["status"] == "committed":
                    slots, _ = self._reconcile("complete", {"attempt": body["attempt"]})
                else:
                    slots, _ = self._reconcile("recover", {})
                past = find(slots, body["attempt"])
            require(past is not None and past["fence"]["body"]["event"]["body"]["prepare"] == prepare,
                    "attempt does not match custody history")
            return {"status": past["observation"]["body"]["status"], "attempt": body["attempt"], "execution_allowed": False}


class Broker:
    def __init__(self, trust, store, primary, custody, journal, clock, signer, *, fault=lambda _: None):
        self.trust, self.store, self.primary, self.custody, self.journal = trust, store, primary, custody, journal
        self.clock, self.signer, self.fault = clock, signer, fault

    def prepare(self, proposal, peer):
        attempt = attempt_id(proposal, peer)
        name = "prepare/" + attempt
        with self.store.transaction(write=True) as db:
            old = db.execute("SELECT value FROM objects WHERE name=?", (name,)).fetchone()
            if old:
                result = canonical(old[0])
                body = self.trust.open("prepare", result)
                require(body["attempt"] == attempt and body["requester"] == peer and body["proposal"] == proposal,
                        "stored preparation mismatch")
                return result
            require(db.execute("SELECT count(*) FROM objects WHERE name LIKE 'prepare/%'").fetchone()[0] < 64,
                    "broker preparation capacity exhausted")
            p, c = agreed(self.trust, self.primary, self.custody, allow_pending=True)
            past = find(c["slots"], attempt)
            event = past["fence"]["body"]["event"] if past else (
                c["pending"]["fence"]["body"]["event"] if c["pending"] else p["draft"])
            if event is not None:
                proof = event["body"]["prepare"]
                prepared = self.trust.open("prepare", proof)
                require(prepared["proposal"] == proposal and prepared["requester"] == peer
                        and prepared["attempt"] == attempt, "different already staged proposal")
            else:
                snapshot, previous, _ = history(self.trust, c["slots"])
                now = self.clock()
                proposal_check(self.trust, proposal, peer, snapshot, now)
                proof = self.trust.sign("prepare", {"trust": self.trust.binding, "previous": previous,
                                                    "proposal": proposal, "requester": peer, "attempt": attempt,
                                                    "time": clock_body(now)}, "broker", self.signer)
            create_object(db, name, proof)
        self.fault("broker-prepared")
        return proof

    def receipt_body(self, attempt, peer):
        _, c = agreed(self.trust, self.primary, self.custody)
        slots = c["slots"]
        slot = find(slots, attempt)
        require(slot is not None, "no custody-confirmed attempt")
        fence = slot["fence"]["body"]
        prepare = fence["event"]["body"]["prepare"]["body"]
        require(prepare["requester"] == peer, "receipt requester mismatch")
        observed = slot["observation"]["body"]
        require(observed["status"] == "IN_WINDOW", "spent event has no timely custody evidence")
        confirmed = self.journal("confirmed", {"attempt": attempt, "head": digest("confirmed-history", slots)})
        require(confirmed == {"confirmed": True}, "projection not confirmed")
        proposal = prepare["proposal"]["body"]
        body = {"trust": self.trust.binding, "journal_id": proposal["journal_id"], "epoch": proposal["epoch"],
                "operation_id": proposal["operation_id"], "policy_hash": proposal["policy_hash"],
                "predecessor": proposal["previous_entry_hash"], "requester": peer, "attempt": attempt,
                "proposal_hash": digest("proposal", prepare["proposal"]), "event": fence["identity"],
                "reservation_hash": digest("fence-record", slot["fence"]),
                "observation_hash": digest("observation-record", slot["observation"]),
                "observation_time": observed["time"], "status": "consumed", "execution_allowed": False}
        return body | {"receipt_id": digest("receipt-identity", body)}

    def dispatch(self, peer, route, request):
        requester_allowed(self.trust, peer)
        if route == "prepare":
            keys(request, "proposal")
            return self.prepare(request["proposal"], peer)
        if route == "verify":
            signed = self.trust.open("receipt", request)
            require(signed == self.receipt_body(signed.get("attempt"), peer), "receipt differs from anchored identity")
            return {"verified": True, "execution_allowed": False}
        require(route == "receipt", "unsupported 2S broker route")
        keys(request, "attempt")
        body = self.receipt_body(request["attempt"], peer)
        name = "receipt/" + body["receipt_id"]
        with self.store.transaction(write=True) as db:
            old = db.execute("SELECT value FROM objects WHERE name=?", (name,)).fetchone()
            result = canonical(old[0]) if old else self.trust.sign("receipt", body, "broker", self.signer)
            require(self.trust.open("receipt", result) == body, "receipt semantics changed")
            create_object(db, name, result)
        if not old:
            self.fault("receipt-stored")
        return result
