"""Local synthetic authorization. This module has no GitHub or campaign integration."""

import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import sqlite3
import stat
import sys
import time

import rfc8785
from cryptography.exceptions import InvalidSignature, UnsupportedAlgorithm
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, utils

from cng import KEY_ID, PROVIDER, PlatformKey

REPOSITORY = "bala-coder-dev/causalatch"
PURPOSE = "causalatch.local-tpm-authorization.v1"
DOMAIN = PURPOSE.encode("ascii") + b"\0"
MAX_JSON = 65536
MAX_AGE = 600
LEDGER_ID = 0x434C5431
LEDGER_SCHEMA = ("CREATE TABLE consumed (nonce TEXT NOT NULL PRIMARY KEY, "
                 "inputs_sha256 TEXT NOT NULL UNIQUE, authorization_sha256 TEXT NOT NULL) STRICT")
PATH = re.compile(r"[a-zA-Z0-9_.-]+(?:/[a-zA-Z0-9_.-]+)*")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def hex_string(value, length):
    return isinstance(value, str) and re.fullmatch(r"[0-9a-f]{%d}" % length, value) is not None


def keys(value, names):
    require(isinstance(value, dict) and value.keys() == set(names.split()), "unexpected JSON fields")


def parse(raw):
    require(len(raw) <= MAX_JSON, "JSON exceeds size limit")

    def unique(items):
        result = dict(items)
        require(len(result) == len(items), "duplicate JSON member")
        return result

    def invalid_constant(_):
        raise ValueError("non-finite JSON value")

    return json.loads(raw.decode("utf-8"), object_pairs_hook=unique, parse_constant=invalid_constant)


def read_small(path):
    with path.open("rb") as stream:
        data = stream.read(MAX_JSON + 1)
    require(len(data) <= MAX_JSON, "input exceeds size limit")
    return data


def digest_json(value):
    return hashlib.sha256(rfc8785.dumps(value)).hexdigest()


def public_identity(public):
    require(isinstance(public, ec.EllipticCurvePublicKey) and isinstance(public.curve, ec.SECP256R1),
            "trusted key must be ECDSA P-256")
    der = public.public_bytes(serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)
    return hashlib.sha256(der).hexdigest()


def validate_paths(paths):
    require(all(isinstance(p, str) and len(p) <= 240 and PATH.fullmatch(p) and not any(
        part in (".", "..") or part.endswith(".") or Path(part).is_reserved() for part in p.split("/"))
        for p in paths), "invalid input path")
    require(len({p.lower() for p in paths}) == len(paths), "duplicate input path")


def input_path(root, name):
    path = root
    for part in name.split("/"):
        path = path / part
        require(not path.is_symlink() and not path.is_junction(), "input contains a symlink or junction")
    require(path.resolve(strict=True).is_relative_to(root) and path.is_file(), "input escaped the root")
    return path


def file_state(info):
    # Windows can report different ctime semantics for path stat and fstat.
    return info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns


def file_digest(root, name):
    path = input_path(root, name)
    before = file_state(path.stat())
    with path.open("rb") as stream:
        opened = os.fstat(stream.fileno())
        require(stat.S_ISREG(opened.st_mode) and file_state(opened) == before,
                "authorization input changed before hashing")
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
        require(file_state(os.fstat(stream.fileno())) == before
                and file_state(input_path(root, name).stat()) == before,
                "authorization input changed during hashing")
    return digest


def binding(spec, root):
    keys(spec, "repository commit workflow benchmark_config fixtures")
    require(spec["repository"] == REPOSITORY and hex_string(spec["commit"], 40), "invalid repository or commit")
    fixtures = spec["fixtures"]
    require(isinstance(fixtures, list) and 1 <= len(fixtures) <= 64, "invalid fixture list")
    paths = [spec["workflow"], spec["benchmark_config"], *fixtures]
    validate_paths(paths)
    root = root.resolve(strict=True)
    return {
        "repository": spec["repository"], "commit": spec["commit"],
        "workflow": {"path": paths[0], "sha256": file_digest(root, paths[0])},
        "benchmark_config": {"path": paths[1], "sha256": file_digest(root, paths[1])},
        "fixtures": {path: file_digest(root, path) for path in fixtures},
    }


def signed_digest(manifest):
    return hashlib.sha256(DOMAIN + rfc8785.dumps(manifest)).digest()


def sign(target, key, now, lifetime):
    require(type(lifetime) is int and 1 <= lifetime <= MAX_AGE, "invalid authorization lifetime")
    manifest = {"purpose": PURPOSE, "key_id": KEY_ID, "public_key_sha256": public_identity(key.public_key),
                "nonce": secrets.token_hex(32), "issued_at": now, "expires_at": now + lifetime,
                "inputs": target, "inputs_sha256": digest_json(target)}
    signature = key.sign_sha256(signed_digest(manifest))
    encoded = base64.urlsafe_b64encode(signature).rstrip(b"=").decode("ascii")
    raw = rfc8785.dumps({"manifest": manifest, "signature": encoded})
    require(len(raw) <= MAX_JSON, "authorization exceeds JSON size limit")
    return raw


def initialize_ledger(path):
    # An absent ledger is never created by verification. Provision it explicitly once.
    with path.open("xb"):
        pass
    db = sqlite3.connect(path)
    try:
        db.execute("PRAGMA synchronous=FULL")
        with db:
            db.execute("BEGIN IMMEDIATE")
            db.execute(f"PRAGMA application_id={LEDGER_ID}")
            db.execute(LEDGER_SCHEMA)
    finally:
        db.close()


def consume(path, manifest, authorization_sha, clock):
    db = sqlite3.connect(path.resolve().as_uri() + "?mode=rw", uri=True, timeout=5)
    try:
        db.execute("PRAGMA synchronous=FULL")
        db.execute("PRAGMA trusted_schema=OFF")
        with db:
            db.execute("BEGIN IMMEDIATE")
            require(db.execute("PRAGMA application_id").fetchone() == (LEDGER_ID,), "invalid replay ledger")
            schema = db.execute("SELECT type, name, sql FROM sqlite_schema WHERE sql IS NOT NULL").fetchall()
            require(schema == [("table", "consumed", LEDGER_SCHEMA)], "unexpected replay ledger schema")
            require(manifest["issued_at"] <= clock() < manifest["expires_at"], "expired or not yet valid")
            if db.execute("SELECT 1 FROM consumed WHERE nonce=?", (manifest["nonce"],)).fetchone():
                raise ValueError("reused nonce")
            if db.execute("SELECT 1 FROM consumed WHERE inputs_sha256=?", (manifest["inputs_sha256"],)).fetchone():
                raise ValueError("duplicate authorization inputs")
            inserted = db.execute("INSERT INTO consumed VALUES (?, ?, ?)",
                                  (manifest["nonce"], manifest["inputs_sha256"], authorization_sha))
            require(inserted.rowcount == 1, "replay ledger did not record consumption")
    finally:
        db.close()


def verify(raw, expected, public, fingerprint, ledger, clock=lambda: int(time.time())):
    envelope = parse(raw)
    keys(envelope, "manifest signature")
    require(rfc8785.dumps(envelope) == raw, "non-canonical authorization JSON")
    manifest = envelope["manifest"]
    keys(manifest, "purpose key_id public_key_sha256 nonce issued_at expires_at inputs inputs_sha256")
    require(hex_string(fingerprint, 64) and fingerprint == public_identity(public), "trusted fingerprint mismatch")
    require(manifest["purpose"] == PURPOSE and manifest["key_id"] == KEY_ID
            and manifest["public_key_sha256"] == fingerprint, "wrong authorization purpose or key")
    require(hex_string(manifest["nonce"], 64), "invalid nonce")
    issued, expires = manifest["issued_at"], manifest["expires_at"]
    require(type(issued) is int and type(expires) is int and 0 < issued < expires
            and expires - issued <= MAX_AGE, "invalid authorization timestamps")
    encoded = envelope["signature"]
    require(isinstance(encoded, str) and re.fullmatch(r"[a-zA-Z0-9_-]{86}", encoded), "invalid signature encoding")
    sig = base64.urlsafe_b64decode(encoded + "==")
    require(base64.urlsafe_b64encode(sig).rstrip(b"=").decode("ascii") == encoded, "non-canonical signature encoding")
    integers = (int.from_bytes(sig[i:i + 32], "big") for i in (0, 32))
    try:
        public.verify(utils.encode_dss_signature(*integers), signed_digest(manifest), ec.ECDSA(utils.Prehashed(hashes.SHA256())))
    except InvalidSignature:
        raise ValueError("invalid signature") from None
    require(manifest["inputs"] == expected and manifest["inputs_sha256"] == digest_json(expected),
            "authorization inputs mismatch")
    authorization_sha = digest_json(manifest)
    consume(ledger, manifest, authorization_sha, clock)
    return {"status": "accepted", "purpose": PURPOSE, "key_id": KEY_ID, "public_key_sha256": fingerprint,
            "nonce": manifest["nonce"], "inputs_sha256": manifest["inputs_sha256"],
            "authorization_sha256": authorization_sha, "expires_at": expires}


def write_new(path, data):
    with path.open("xb") as stream:
        stream.write(data)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    key = commands.add_parser("inspect-key")
    key.add_argument("--public-key", type=Path, required=True)
    ledger = commands.add_parser("init-ledger")
    ledger.add_argument("--ledger", type=Path, required=True)
    for action in ("sign", "verify"):
        command = commands.add_parser(action)
        command.add_argument("--root", type=Path, required=True)
        command.add_argument("--spec", type=Path, required=True)
        command.add_argument("--authorization", type=Path, required=True)
        if action == "sign":
            command.add_argument("--lifetime", type=int, default=300)
        else:
            command.add_argument("--public-key", type=Path, required=True)
            command.add_argument("--fingerprint", required=True)
            command.add_argument("--ledger", type=Path, required=True)
    args = parser.parse_args()
    report = {"operation": args.action, "status": "ok"}
    try:
        if args.action == "inspect-key":
            with PlatformKey() as platform:
                pem = platform.public_key.public_bytes(serialization.Encoding.PEM,
                                                       serialization.PublicFormat.SubjectPublicKeyInfo)
                write_new(args.public_key, pem)
                report.update(provider=PROVIDER, key_id=KEY_ID, scope="current-user", algorithm="ECDSA P-256",
                              public_key_sha256=public_identity(platform.public_key), export_policy=platform.export_policy,
                              implementation_flags=platform.impl_type, hardware_attestation="not-established")
        elif args.action == "init-ledger":
            initialize_ledger(args.ledger)
        else:
            target = binding(parse(read_small(args.spec)), args.root)
            if args.action == "sign":
                with PlatformKey() as platform:
                    raw = sign(target, platform, int(time.time()), args.lifetime)
                write_new(args.authorization, raw)
                report.update(key_id=KEY_ID, public_key_sha256=parse(raw)["manifest"]["public_key_sha256"],
                              inputs_sha256=digest_json(target))
            else:
                public = serialization.load_pem_public_key(read_small(args.public_key))
                report.update(verify(read_small(args.authorization), target, public, args.fingerprint, args.ledger))
    except (ValueError, OSError, sqlite3.Error, RecursionError, UnsupportedAlgorithm) as error:
        print(json.dumps({"operation": args.action, "status": "rejected", "reason": str(error)}, sort_keys=True))
        return 1
    print(json.dumps(report, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
