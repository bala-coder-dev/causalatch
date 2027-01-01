"""Disposable SQLite implementations of create-only objects and a projection."""

from contextlib import closing, contextmanager
from pathlib import Path
import sqlite3

import rfc8785

from authorize import require

LIMIT = 2 * 1024 * 1024
SCHEMA = {
    "metadata": "CREATE TABLE metadata (identity TEXT NOT NULL PRIMARY KEY) STRICT",
    "objects": "CREATE TABLE objects (name TEXT NOT NULL PRIMARY KEY, value BLOB NOT NULL) STRICT",
    "projection": "CREATE TABLE projection (id INTEGER PRIMARY KEY CHECK(id=1), history BLOB NOT NULL, pending BLOB) STRICT",
}


class Store:
    def __init__(self, path, identity, projection=False):
        self.path = Path(path).absolute()
        self.identity = identity
        self.schema = {"metadata": SCHEMA["metadata"],
                       **({"projection": SCHEMA["projection"]} if projection else {"objects": SCHEMA["objects"]})}

    def create(self):
        with self.path.open("xb"):
            pass
        with closing(self._connect()) as db, db:
            db.execute("BEGIN IMMEDIATE")
            for sql in self.schema.values():
                db.execute(sql)
            db.execute("INSERT INTO metadata VALUES (?)", (self.identity,))
            if "projection" in self.schema:
                db.execute("INSERT INTO projection VALUES (1, ?, NULL)", (b"[]",))

    def _connect(self):
        db = sqlite3.connect(self.path.as_uri() + "?mode=rw", uri=True, timeout=5)
        try:
            db.setlimit(sqlite3.SQLITE_LIMIT_LENGTH, LIMIT + 4096)
            db.execute("PRAGMA trusted_schema=OFF")
            db.execute("PRAGMA synchronous=EXTRA")
            require(db.execute("PRAGMA journal_mode").fetchone() == ("delete",), "unexpected storage journal mode")
            return db
        except BaseException:
            db.close()
            raise

    @contextmanager
    def transaction(self, *, write=False):
        with closing(self._connect()) as db, db:
            db.execute("BEGIN IMMEDIATE" if write else "BEGIN")
            schema = db.execute("SELECT type, name, sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY name").fetchall()
            require(schema == [("table", name, sql) for name, sql in sorted(self.schema.items())], "invalid simulator schema")
            require(db.execute("SELECT identity FROM metadata").fetchall() == [(self.identity,)], "wrong storage identity")
            require(db.execute("PRAGMA integrity_check(1)").fetchall() == [("ok",)], "simulator database corrupt")
            yield db


def create_object(db, name, body):
    raw = rfc8785.dumps(body)
    require(len(raw) <= LIMIT, "object exceeds simulator limit")
    prior = db.execute("SELECT value FROM objects WHERE name=?", (name,)).fetchone()
    if prior is not None:
        require(prior == (raw,), "create-only object conflict")
        return
    db.execute("INSERT INTO objects VALUES (?, ?)", (name, raw))
