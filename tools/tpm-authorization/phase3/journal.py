"""Local Witness journal. Receipts are verified against a live, intact journal."""

from contextlib import closing
from dataclasses import dataclass, field
from pathlib import Path
import sqlite3
from types import MappingProxyType
from typing import Callable

import rfc8785

from authorize import MAX_JSON, hex_string, keys, require
from .policy import Policy, Snapshot, TimeWindow
from .wire import decode, identifier, object_hash, validate_body
from .witness import verify_proposal

APP_ID = 0x434C5732
MAX_EVENTS = 1024
PAGE_SIZE = 4096
MAX_PAGES = 24576
SCHEMA = {
    "journal_head": ("CREATE TABLE journal_head (singleton INTEGER NOT NULL PRIMARY KEY CHECK(singleton=1), "
                     "catalog_hash TEXT NOT NULL, seq INTEGER NOT NULL CHECK(seq>=0), head TEXT NOT NULL) STRICT"),
    "journal_events": ("CREATE TABLE journal_events (seq INTEGER NOT NULL PRIMARY KEY CHECK(seq>0), "
                       "previous_hash TEXT NOT NULL, event_hash TEXT NOT NULL UNIQUE, "
                       "operation_id TEXT NOT NULL UNIQUE, challenge_nonce TEXT NOT NULL UNIQUE, "
                       "manifest_nonce TEXT NOT NULL UNIQUE, proposal_digest TEXT NOT NULL UNIQUE, "
                       "entry BLOB NOT NULL) STRICT"),
}


@dataclass(frozen=True, slots=True)
class WitnessJournal:
    path: Path
    policies: tuple[Policy, ...]
    clock: Callable[[], TimeWindow] = field(repr=False)
    _catalog: MappingProxyType = field(init=False, repr=False)
    _catalog_hash: str = field(init=False)
    genesis: str = field(init=False)

    def __post_init__(self):
        policies = tuple(self.policies)
        require(bool(policies) and all(type(policy) is Policy for policy in policies), "invalid Witness policy catalog")
        require(callable(self.clock), "invalid Witness clock")
        first = policies[0]
        require(all((p.context["journal_id"], p.context["epoch"], p.authority_id, p.witness_id) ==
                    (first.context["journal_id"], first.context["epoch"], first.authority_id, first.witness_id)
                    for p in policies), "policies do not share a journal, epoch, and service identities")
        catalog = {p.context["policy_hash"]: p for p in policies}
        require(len(catalog) == len(policies), "duplicate Witness policy")
        catalog_hash = object_hash("journal-catalog", sorted(catalog)).hex()
        object.__setattr__(self, "path", Path(self.path).absolute())
        object.__setattr__(self, "policies", policies)
        object.__setattr__(self, "_catalog", MappingProxyType(catalog))
        object.__setattr__(self, "_catalog_hash", catalog_hash)
        object.__setattr__(self, "genesis", object_hash("journal-genesis", {"catalog_hash": catalog_hash}).hex())

    def initialize(self):
        # Reopening never enters this path. An incomplete initialization remains unusable.
        with self.path.open("xb"):
            pass
        with closing(self._connect()) as db, db:
            db.execute(f"PRAGMA page_size={PAGE_SIZE}")
            db.execute("BEGIN IMMEDIATE")
            db.execute(f"PRAGMA application_id={APP_ID}")
            for sql in SCHEMA.values():
                db.execute(sql)
            db.execute("INSERT INTO journal_head VALUES (1, ?, 0, ?)", (self._catalog_hash, self.genesis))

    def _connect(self):
        db = sqlite3.connect(self.path.as_uri() + "?mode=rw", uri=True, timeout=5)
        try:
            db.setlimit(sqlite3.SQLITE_LIMIT_LENGTH, 2 * MAX_JSON)
            db.execute("PRAGMA trusted_schema=OFF")
            db.execute("PRAGMA synchronous=EXTRA")
            require(db.execute("PRAGMA journal_mode").fetchone() == ("delete",), "unexpected journal mode")
            db.execute(f"PRAGMA max_page_count={MAX_PAGES}")
            return db
        except BaseException:
            db.close()
            raise

    def _verify_entry(self, entry, snapshot):
        keys(entry, "version proposal verification")
        require(type(entry["version"]) is int and entry["version"] == 1, "unsupported entry version")
        verification = entry["verification"]
        keys(verification, "authority_id witness_id requester_id policy_hash earliest latest")
        require(all(identifier(verification[name]) for name in ("authority_id", "witness_id", "requester_id"))
                and hex_string(verification["policy_hash"], 64), "invalid verification metadata")
        proposal = entry["proposal"]
        keys(proposal, "body key_id signature")
        body = proposal["body"]
        validate_body("journal_proposal", body)
        policy = self._catalog.get(body["policy_hash"])
        require(policy is not None and verification["policy_hash"] == body["policy_hash"]
                and verification["witness_id"] == policy.witness_id, "proposal is outside the Witness policy catalog")
        time = TimeWindow(verification["earliest"], verification["latest"])
        operation = verify_proposal(policy, snapshot, time, verification["authority_id"],
                                    verification["requester_id"], proposal)
        return (
            snapshot.sequence + 1, snapshot.head, object_hash("journal-entry", entry).hex(), operation,
            body["payload"]["challenge"]["body"]["challenge_nonce"],
            body["payload"]["request"]["body"]["manifest_nonce"],
            object_hash("proposal-envelope", proposal).hex(), rfc8785.dumps(entry),
        )

    def _audit(self, db):
        require(db.execute("PRAGMA application_id").fetchone() == (APP_ID,), "invalid Witness journal format")
        require(db.execute("PRAGMA page_size").fetchone() == (PAGE_SIZE,)
                and db.execute("PRAGMA page_count").fetchone()[0] <= MAX_PAGES, "journal exceeds storage limits")
        schema = db.execute("SELECT type, name, sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY name").fetchall()
        require(schema == [("table", name, sql) for name, sql in sorted(SCHEMA.items())], "invalid Witness journal schema")
        heads = db.execute("SELECT singleton, catalog_hash, seq, head FROM journal_head").fetchall()
        require(len(heads) == 1 and heads[0][:2] == (1, self._catalog_hash), "invalid Witness journal head or policy catalog")
        require(0 <= heads[0][2] <= MAX_EVENTS and hex_string(heads[0][3], 64), "invalid Witness journal head")
        require(db.execute("PRAGMA integrity_check(1)").fetchall() == [("ok",)], "Witness database integrity check failed")
        seq, head = 0, self.genesis
        operations, challenges, manifests, receipts = set(), set(), set(), {}
        rows = db.execute("SELECT * FROM journal_events ORDER BY seq LIMIT ?", (MAX_EVENTS + 1,))
        for row in rows:
            require(row[0] == seq + 1 <= MAX_EVENTS and row[1] == head, "journal sequence or predecessor mismatch")
            entry = decode(row[-1])
            require(row == self._verify_entry(entry, Snapshot(seq, head)), "journal entry or indexed metadata mismatch")
            seq, _, head, operation, challenge, manifest, proposal_digest, _ = row
            require(operation not in operations and challenge not in challenges and manifest not in manifests
                    and proposal_digest not in receipts, "duplicate event or consumption identity")
            operations.add(operation)
            challenges.add(challenge)
            manifests.add(manifest)
            receipts[proposal_digest] = _receipt(entry, row)
        require(heads[0][2:] == (seq, head), "Witness journal head does not match complete history")
        return Snapshot(seq, head, frozenset(challenges), frozenset(manifests), frozenset(operations)), receipts

    def consume(self, proposal_raw, authority_peer, requester_peer):
        """Append once. A retry must use lookup for an already committed proposal."""
        proposal = decode(proposal_raw)
        keys(proposal, "body key_id signature")
        validate_body("journal_proposal", proposal["body"])
        with closing(self._connect()) as db:
            with db:
                db.execute("BEGIN IMMEDIATE")
                snapshot, _ = self._audit(db)
                require(snapshot.sequence < MAX_EVENTS, "Witness journal event capacity exhausted")
                time = self.clock()
                require(type(time) is TimeWindow, "invalid Witness time source")
                entry = {"version": 1, "proposal": proposal,
                         "verification": {"authority_id": authority_peer, "requester_id": requester_peer,
                                          "witness_id": self.policies[0].witness_id,
                                          "policy_hash": proposal["body"]["policy_hash"],
                                          "earliest": time.earliest, "latest": time.latest}}
                row = self._verify_entry(entry, snapshot)
                require(len(row[-1]) <= MAX_JSON, "journal entry exceeds size limit")
                db.execute("INSERT INTO journal_events VALUES (?, ?, ?, ?, ?, ?, ?, ?)", row)
                updated = db.execute("UPDATE journal_head SET seq=?, head=? WHERE singleton=1 AND seq=? AND head=?",
                                     (row[0], row[2], snapshot.sequence, snapshot.head))
                require(updated.rowcount == 1, "Witness head update failed")
                commit_time = self.clock()
                require(type(commit_time) is TimeWindow and commit_time.earliest >= time.earliest
                        and commit_time.latest >= time.latest, "Witness time regressed before commit")
                payload = proposal["body"]["payload"]
                for kind, lifetime in (("challenge", 120), ("request", 600), ("approval", 600)):
                    commit_time.check(payload[kind]["body"], lifetime, kind)
        # The context manager has committed and closed SQLite before a receipt exists.
        return _receipt(entry, row)

    def recover(self):
        with closing(self._connect()) as db, db:
            db.execute("BEGIN")
            snapshot, _ = self._audit(db)
            return snapshot

    def lookup(self, proposal_digest):
        require(hex_string(proposal_digest, 64), "invalid proposal digest")
        with closing(self._connect()) as db, db:
            db.execute("BEGIN")
            _, receipts = self._audit(db)
            return receipts.get(proposal_digest)

    def verify_receipt(self, raw):
        receipt = decode(raw)
        require(isinstance(receipt, dict), "invalid receipt")
        actual = self.lookup(receipt.get("proposal_digest"))
        require(actual is not None and rfc8785.dumps(actual) == raw, "receipt does not match the committed Witness record")
        return actual


def _receipt(entry, row):
    seq, previous, head, operation, _, _, proposal_digest, _ = row
    return {"version": 1, "journal_id": entry["proposal"]["body"]["journal_id"],
            "epoch": entry["proposal"]["body"]["epoch"], "operation_id": operation,
            "sequence": f"{seq:016x}", "previous_hash": previous, "event_hash": head,
            "proposal_digest": proposal_digest, "status": "consumed", "execution_allowed": False,
            "verification": entry["verification"]}
