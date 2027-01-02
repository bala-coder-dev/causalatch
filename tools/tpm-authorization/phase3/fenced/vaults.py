"""Independent custody slot reservation, one-shot commit grant, and observation."""

import secrets
from threading import Lock
import time

from authorize import hex_string, keys, require
from ..policy import TimeWindow
from ..wire import SAFE_INT
from ..simulator.protocol import MAX_EVENTS, canonical, clock_body, time_from, window_check
from ..simulator.store import create_object
from .protocol import (check_event, checked_fence, checked_grant, checked_observation, digest, elapsed_seconds, events_for,
                       find, history, progresses)


def objects(db):
    rows = db.execute("SELECT name, value FROM objects ORDER BY name LIMIT ?", (4 * MAX_EVENTS + 1,)).fetchall()
    require(len(rows) <= 4 * MAX_EVENTS, "2S vault object capacity exceeded")
    return {name: canonical(value) for name, value in rows}


def read(call, trust, role):
    nonce = secrets.token_hex(32)
    result = trust.open(role + "-view", call("observe", {"nonce": nonce}))
    require(result.get("nonce") == nonce, "stale 2S vault response")
    if role == "primary":
        keys(result, "trust nonce events draft fence_pin grant_pin")
        require(isinstance(result["events"], list) and len(result["events"]) <= MAX_EVENTS, "invalid primary view")
    else:
        keys(result, "trust nonce slots pending")
        snapshot, previous, floor = history(trust, result["slots"])
        check_pending(trust, result["pending"], snapshot, previous, floor)
    return result


def check_pending(trust, pending, snapshot, previous, floor):
    if pending is None:
        return
    keys(pending, "fence grant observation")
    fence = checked_fence(trust, pending["fence"], snapshot, previous)
    require(floor is None or progresses(time_from(fence["time"]), floor), "custody floor regressed")
    if pending["grant"] is None:
        require(pending["observation"] is None, "observation without grant")
        return
    grant = checked_grant(trust, pending["grant"], pending["fence"], fence)
    if pending["observation"] is not None:
        checked_observation(trust, pending["observation"], pending["grant"], grant, fence)


class Primary:
    def __init__(self, trust, store, signer, custody, *, fault=lambda _: None):
        self.trust, self.store, self.signer, self.custody, self.fault = trust, store, signer, custody, fault
        self.lock = Lock()

    def _state(self, db):
        remaining = objects(db)
        events, draft, fence_pin, grant_pin = [], None, None, None
        for index in range(1, MAX_EVENTS + 1):
            candidate = remaining.pop(f"draft/{index:016x}", None)
            event = remaining.pop(f"event/{index:016x}", None)
            fence = remaining.pop(f"fence-pin/{index:016x}", None)
            grant = remaining.pop(f"grant-pin/{index:016x}", None)
            require(fence is None or candidate is not None, "primary fence pin without draft")
            require(grant is None or fence is not None, "primary grant pin without fence")
            if fence is not None:
                signed = self.trust.open("fence", fence)
                require(signed["event"] == candidate, "primary pin differs from draft")
                if grant is not None:
                    checked_grant(self.trust, grant, fence, signed)
            if event is None:
                draft, fence_pin, grant_pin = candidate, fence, grant
                break
            require(candidate == event and grant is not None, "primary event has no matching granted draft")
            self.trust.open("event", event)
            events.append(event)
        if draft is not None:
            self.trust.open("event", draft)
        require(not remaining, "unexpected primary object or sequence gap")
        return events, draft, fence_pin, grant_pin

    def dispatch(self, peer, route, data):
        if route == "observe":
            require(peer in {"journal", "broker", "custody"}, "primary storage access denied")
            keys(data, "nonce")
            require(hex_string(data["nonce"], 64), "invalid observation nonce")
            with self.store.transaction() as db:
                events, draft, fence, grant = self._state(db)
            return self.trust.sign("primary-view", {"trust": self.trust.binding, "nonce": data["nonce"],
                                                     "events": events, "draft": draft, "fence_pin": fence,
                                                     "grant_pin": grant}, "primary", self.signer)
        require(peer == "journal" and route == "append", "primary storage access denied")
        with self.lock:
            return self._append(data)

    def _append(self, prepare):
        candidate = self.trust.open("prepare", prepare)
        custody = read(self.custody, self.trust, "custody")
        slots = custody["slots"]
        snapshot, previous, _ = history(self.trust, slots)
        prior = find(slots, candidate.get("attempt"))
        if prior is not None:
            require(prior["fence"]["body"]["event"]["body"]["prepare"] == prepare, "different confirmed preparation")
        pending = custody["pending"]
        with self.store.transaction(write=True) as db:
            events, draft, fence_pin, grant_pin = self._state(db)
            require(events == events_for(slots) or (pending and events == events_for(slots) + [pending["fence"]["body"]["event"]]),
                    "primary and custody histories diverge")
            check_remote_pins(fence_pin, grant_pin, pending)
            if prior is not None:
                return {"status": "already_spent"}
            if pending is not None:
                reserved = pending["fence"]["body"]["event"]
                require(reserved["body"]["prepare"] == prepare and (draft is None or draft == reserved),
                        "different event at custody-reserved slot")
                if pending["grant"] is not None:
                    # No second write permit, including if primary was restored to a pre-commit image.
                    return {"status": "already_spent" if len(events) > len(slots) else "HOLD"}
                event = reserved
            else:
                require(snapshot.sequence < MAX_EVENTS, "2S journal capacity exhausted")
                if draft is not None:
                    require(draft["body"]["prepare"] == prepare, "different event at drafted slot")
                    event = draft
                else:
                    event = self.trust.sign("event", {"trust": self.trust.binding, "prepare": prepare}, "primary", self.signer)
            identity = check_event(self.trust, event, snapshot, previous)
            sequence = identity["sequence"]
            create_object(db, f"draft/{sequence}", event)
        if draft is None:
            self.fault("primary-draft")
        fence_envelope = self.custody("reserve", {"attempt": identity["attempt"]})
        fence = checked_fence(self.trust, fence_envelope, snapshot, previous)
        require(fence["event"] == event and fence["identity"] == identity, "custody reserved different event")
        with self.store.transaction(write=True) as db:
            create_object(db, f"fence-pin/{sequence}", fence_envelope)
        if fence_pin is None:
            self.fault("primary-fence-pinned")
        grant = self.custody("grant", {"attempt": identity["attempt"]})
        checked_grant(self.trust, grant, fence_envelope, fence)
        with self.store.transaction(write=True) as db:
            create_object(db, f"grant-pin/{sequence}", grant)
        self.fault("primary-grant-pinned")
        with self.store.transaction(write=True) as db:
            latest, saved, pinned_fence, pinned_grant = self._state(db)
            require(latest == events_for(slots) and saved == event and pinned_fence == fence_envelope
                    and pinned_grant == grant, "primary draft changed before commit")
            self.fault("primary-before-write")
            create_object(db, f"event/{sequence}", event)
        self.fault("primary-commit")
        return {"status": "committed"}


def check_remote_pins(fence_pin, grant_pin, pending):
    if fence_pin is not None:
        require(pending is not None and pending["fence"] == fence_pin, "custody lost or changed the pinned fence")
    if grant_pin is not None:
        require(pending is not None and pending["grant"] == grant_pin, "custody lost or changed the pinned grant")


class Custody:
    def __init__(self, trust, store, signer, primary, clock, *, monotonic=time.monotonic_ns, fault=lambda _: None):
        self.trust, self.store, self.signer, self.primary, self.clock = trust, store, signer, primary, clock
        self.monotonic, self.fault = monotonic, fault
        self.lock = Lock()
        self.live_grant = None

    def _state(self, db):
        remaining = objects(db)
        slots, pending = [], None
        for index in range(1, MAX_EVENTS + 1):
            seq = f"{index:016x}"
            fence = remaining.pop(f"fence/{seq}", None)
            grant = remaining.pop(f"grant/{seq}", None)
            observation = remaining.pop(f"observation/{seq}", None)
            confirmation = remaining.pop(f"confirmed/{seq}", None)
            if fence is None:
                require(grant is None and observation is None and confirmation is None, "custody evidence without fence")
                break
            slot = {"fence": fence, "grant": grant, "observation": observation}
            if confirmation is None:
                pending = slot
                break
            require(confirmation == digest("confirmed-slot", slot), "custody confirmation mismatch")
            slots.append(slot)
        require(not remaining, "unexpected custody object or sequence gap")
        snapshot, previous, floor = history(self.trust, slots)
        check_pending(self.trust, pending, snapshot, previous, floor)
        return slots, pending, snapshot, previous, floor

    def dispatch(self, peer, route, data):
        if route == "observe":
            require(peer in {"journal", "broker", "primary"}, "custody storage access denied")
            keys(data, "nonce")
            require(hex_string(data["nonce"], 64), "invalid observation nonce")
            with self.store.transaction() as db:
                slots, pending, *_ = self._state(db)
            return self.trust.sign("custody-view", {"trust": self.trust.binding, "nonce": data["nonce"],
                                                     "slots": slots, "pending": pending}, "custody", self.signer)
        if route in {"reserve", "grant"}:
            require(peer == "primary", "custody storage access denied")
            keys(data, "attempt")
            with self.lock:
                return self._prepare(route, data["attempt"])
        require(peer == "journal" and route in {"complete", "recover"}, "custody storage access denied")
        keys(data, "attempt" if route == "complete" else "")
        with self.lock:
            return self._finish(data.get("attempt"))

    def _prepare(self, route, attempt):
        remote = read(self.primary, self.trust, "primary")
        with self.store.transaction(write=True) as db:
            slots, pending, snapshot, previous, floor = self._state(db)
            require(remote["events"] == events_for(slots) and remote["draft"] is not None, "no fresh primary draft")
            check_remote_pins(remote["fence_pin"], remote["grant_pin"], pending)
            draft = remote["draft"]
            identity = check_event(self.trust, draft, snapshot, previous)
            require(attempt == identity["attempt"], "draft attempt identity mismatch")
            seq = identity["sequence"]
            if pending is not None:
                require(pending["fence"]["body"]["event"] == draft, "different event at custody-reserved slot")
                if route == "reserve":
                    return pending["fence"]
                require(pending["grant"] is None, "custody commit grant already spent or ambiguous")
                floor = time_from(pending["fence"]["body"]["time"])
            else:
                require(route == "reserve", "no reservation to grant")
            start = self.monotonic() if route == "grant" else None
            now = self.clock()
            clock_body(now)
            require(floor is None or progresses(now, floor), "custody time below persisted floor")
            window_check(draft["body"]["prepare"]["body"]["proposal"], now)
            if route == "reserve":
                signed = self.trust.sign("fence", {"trust": self.trust.binding, "identity": identity, "event": draft,
                                                   "time": clock_body(now)}, "custody", self.signer)
            else:
                signed = self.trust.sign("grant", {"trust": self.trust.binding, "identity": identity,
                                                   "fence_hash": digest("fence-record", pending["fence"]),
                                                   "time": clock_body(now)}, "custody", self.signer)
            create_object(db, f"{'fence' if route == 'reserve' else 'grant'}/{seq}", signed)
        if route == "grant":
            self.live_grant = (digest("grant-record", signed), start)
        self.fault("custody-fence" if route == "reserve" else "custody-grant")
        return signed

    def _observe_commit(self, slot, attempt):
        fence, grant = slot["fence"]["body"], slot["grant"]["body"]
        grant_hash = digest("grant-record", slot["grant"])
        floor = time_from(grant["time"])
        observation, status, elapsed = floor, "SPENT_UNCONFIRMED", None
        # Recovery never creates a positive opinion from a later clock reading.
        if attempt == fence["identity"]["attempt"] and self.live_grant and self.live_grant[0] == grant_hash:
            sampled = None
            try:
                sampled = self.clock()
                clock_body(sampled)
                delta = self.monotonic() - self.live_grant[1]
                require(type(delta) is int and 0 <= delta <= SAFE_INT, "invalid monotonic elapsed evidence")
                elapsed = delta
                require(progresses(sampled, floor), "custody clock regressed")
                bounded = TimeWindow(sampled.earliest, max(sampled.latest, floor.latest + elapsed_seconds(elapsed)))
                window_check(fence["event"]["body"]["prepare"]["body"]["proposal"], bounded)
                observation, status = bounded, "IN_WINDOW"
            except (ValueError, OSError):
                # The grant floor is durable. A fresh but late interval can advance it.
                if type(sampled) is TimeWindow and progresses(sampled, floor):
                    observation = sampled
        return self.trust.sign("observation", {"trust": self.trust.binding, "identity": fence["identity"],
                                                "grant_hash": grant_hash, "time": clock_body(observation),
                                                "elapsed_ns": elapsed, "status": status}, "custody", self.signer)

    def _finish(self, attempt):
        remote = read(self.primary, self.trust, "primary")
        with self.store.transaction(write=True) as db:
            slots, pending, *_ = self._state(db)
            check_remote_pins(remote["fence_pin"], remote["grant_pin"], pending)
            prefix = events_for(slots)
            if remote["events"] == prefix:
                require(pending is None or pending["observation"] is None, "primary behind custody observation")
                return {"status": "HOLD" if pending and pending["grant"] else "RESERVED" if pending else "CURRENT"}
            require(pending is not None and pending["grant"] is not None
                    and remote["events"] == prefix + [pending["fence"]["body"]["event"]],
                    "primary history conflicts with custody fence")
            seq = pending["fence"]["body"]["identity"]["sequence"]
            new = pending["observation"] is None
            if new:
                pending["observation"] = self._observe_commit(pending, attempt)
                history(self.trust, slots + [pending])
                create_object(db, f"observation/{seq}", pending["observation"])
        self.live_grant = None
        if new:
            self.fault("custody-observation")
        with self.store.transaction(write=True) as db:
            current, staged, *_ = self._state(db)
            require(current == slots and staged == pending, "custody observation changed before confirmation")
            create_object(db, f"confirmed/{seq}", digest("confirmed-slot", pending))
        self.fault("custody-confirmation")
        return {"status": pending["observation"]["body"]["status"]}
