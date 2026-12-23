"""Single-node, offline capture and investigation-only restore."""

import argparse
import hashlib
import json
import os
import re
import shutil
import stat
import subprocess
import tempfile
import time
import uuid
from pathlib import Path

IMAGE = "clickhouse/clickhouse-server:25.8.15.35"
VERSION = "25.8.15.35"
TABLE = "causalatch.spans"
WAREHOUSE = "/var/lib/clickhouse/user_files/checkpoint.zip"
FENCE = ".checkpoint-fence"
FILES = ("runtime.db", "telemetry.db", "telemetry.db.initialized", "warehouse.zip")
CHECKPOINT_ID = re.compile(r"[0-9a-f]{32}\Z")
TABLE_UUID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\Z")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def run(*args, **kwargs):
    return subprocess.run(args, check=True, timeout=600, **kwargs)


def get(*args):
    return run(*args, stdout=subprocess.PIPE, text=True).stdout.strip()


def inspect(name):
    return json.loads(get("docker", "inspect", name))[0]


def sql(name, query):
    return get("docker", "exec", name, "clickhouse-client",
               "--show_table_uuid_in_table_create_query_if_not_nil=1", "--query", query)


def syncdir(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def write(path, content):
    with path.open("xb") as stream:
        stream.write(content)
        stream.flush()
        os.fsync(stream.fileno())


def encode(value):
    return (json.dumps(value, sort_keys=True, indent=2) + "\n").encode()


def private(path):
    path = Path(path).absolute()
    info = path.lstat()
    require(stat.S_ISDIR(info.st_mode) and info.st_mode & 0o077 == 0,
            f"expected a private directory: {path}")
    return path


def digest(path):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode), f"expected a regular artifact: {path.name}")
    with path.open("rb") as stream:
        return {"bytes": info.st_size, "sha256": hashlib.file_digest(stream, "sha256").hexdigest()}


def image_id(image):
    return get("docker", "image", "inspect", "--format", "{{.Id}}", image)


def local_docker():
    require(os.name == "posix", "checkpoint orchestration requires a Linux Docker host")
    context = get("docker", "context", "show")
    endpoint = get("docker", "context", "inspect", context, "--format", "{{.Endpoints.docker.Host}}")
    require(endpoint.startswith("unix://") and not os.environ.get("DOCKER_HOST"),
            "checkpoint requires the local Unix Docker socket")
    require(get("docker", "info", "--format", "{{.OSType}}") == "linux",
            "checkpoint requires Linux containers")


def start_warehouse(name, volume):
    run("docker", "run", "-d", "--name", name, "--network", "none", "--restart", "no",
        "--label", "causalatch.checkpoint=isolated", "--memory", "2g",
        "--mount", f"type=volume,source={volume},target=/var/lib/clickhouse",
        "--volume", "/var/lib/clickhouse/user_files", "-e", "CLICKHOUSE_SKIP_USER_SETUP=1",
        IMAGE, "--", "--backups.allowed_path=/var/lib/clickhouse/user_files",
        stdout=subprocess.DEVNULL)
    for _ in range(45):
        try:
            if sql(name, "SELECT version()") == VERSION:
                return
        except subprocess.CalledProcessError:
            pass
        time.sleep(1)
    raise ValueError("isolated ClickHouse did not become ready at the pinned version")


def stop_warehouse(name):
    run("docker", "stop", "--time", "15", name, stdout=subprocess.DEVNULL)
    # Only the disposable container and its anonymous archive scratch go away.
    run("docker", "rm", "-v", name, stdout=subprocess.DEVNULL)


def schema(name, expected_uuid):
    actual = sql(name, "SELECT toString(uuid) FROM system.tables "
                       "WHERE database='causalatch' AND name='spans' "
                       "AND engine='ReplacingMergeTree' AND sorting_key='trace_id, span_id' "
                       "AND partition_key='cityHash64(trace_id) % 16' "
                       "AND startsWith(engine_full, 'ReplacingMergeTree PARTITION BY')")
    require(actual == expected_uuid, "ClickHouse UUID differs from the original spool binding")
    ddl = sql(name, f"SHOW CREATE TABLE {TABLE} FORMAT TabSeparatedRaw")
    require(ddl.startswith(f"CREATE TABLE {TABLE}"), "unexpected warehouse table")
    require(f"UUID '{actual}'" in ddl, "warehouse DDL omitted the original UUID")
    return ddl


def warehouse_digest(name):
    query = (f"SELECT * FROM {TABLE} FINAL ORDER BY trace_id, span_id FORMAT JSONEachRow")
    accumulator = hashlib.sha256()
    size, rows = 0, 0
    with subprocess.Popen(["docker", "exec", name, "clickhouse-client", "--query", query],
                          stdout=subprocess.PIPE) as proc:
        while block := proc.stdout.read(1 << 20):
            accumulator.update(block)
            size += len(block)
            rows += block.count(b"\n")
        require(proc.wait() == 0, "incomplete logical ClickHouse result")
    return {"bytes": size, "rows": rows, "sha256": accumulator.hexdigest()}


def mounted_store(container, dest):
    matches = [mount for mount in container["Mounts"] if mount["Destination"] == dest]
    require(len(matches) == 1, f"expected one mount for {dest}")
    return matches[0]


def fence_source(args, token):
    names = [f"{args.project}-{service}-1" for service in ("collector", "normalizer", "clickhouse")]
    collector, normalizer, warehouse = (inspect(name) for name in names)
    for instance, service in zip((collector, normalizer, warehouse), ("collector", "normalizer", "clickhouse")):
        labels = instance["Config"]["Labels"]
        require(labels.get("com.docker.compose.project") == args.project and
                labels.get("com.docker.compose.service") == service, "wrong Compose source")
    spool = Path(args.spool).resolve(strict=True)
    mount = mounted_store(normalizer, "/spool")
    require(Path(mount["Source"]).resolve(strict=True) / "telemetry.db" == spool,
            "source spool path does not match the normalizer mount")
    env = dict(value.split("=", 1) for value in normalizer["Config"]["Env"] if "=" in value)
    require(env.get("CAUSALATCH_TELEMETRY_SPOOL") == "/spool/telemetry.db",
            "source is not using its durable spool")
    volume = mounted_store(warehouse, "/var/lib/clickhouse")
    require(volume["Type"] == "volume", "warehouse must use a named Docker volume")
    require(warehouse["Image"] == image_id(IMAGE), "source image differs from the pinned ClickHouse image")
    for path in (Path(args.runtime).absolute(), Path(args.spool).absolute()):
        require(stat.S_ISREG(path.lstat().st_mode), "source bbolt path must be a regular file")
        write(Path(str(path) + FENCE), encode({"checkpoint": token, "source": args.project}))
        syncdir(path.parent)
    # Disable policies before stopping containers, including after daemon restart.
    run("docker", "update", "--restart=no", *names, stdout=subprocess.DEVNULL)
    for name in names:
        run("docker", "stop", "--time", "30", name, stdout=subprocess.DEVNULL)
    for name in names:
        source = inspect(name)
        require(not source["State"]["Running"] and source["HostConfig"]["RestartPolicy"]["Name"] == "no",
                "source writer is not fenced")
        require(source["State"]["ExitCode"] == 0 and not source["State"]["OOMKilled"],
                "source writer did not drain and stop cleanly")
    # Isolate administrative connections even if an old container is started
    # manually. Only the trusted local Docker principal retains exec access.
    for network in warehouse["NetworkSettings"]["Networks"]:
        run("docker", "network", "disconnect", "-f", network, names[-1])
    require(not inspect(names[-1])["NetworkSettings"]["Networks"], "source warehouse is still attached to a network")
    holders = get("docker", "ps", "-a", "--filter", "volume=" + volume["Name"], "--format", "{{.Names}}").splitlines()
    require(holders == [names[-1]], "another container can access the source warehouse volume")
    return volume["Name"], normalizer["Image"], env.get("CLICKHOUSE_URL")


def capture(args):
    root = private(args.root)
    token = uuid.uuid4().hex
    stage = Path(tempfile.mkdtemp(prefix=".capture-", dir=root))
    volume, normalizer, endpoint = fence_source(args, token)
    name = "causalatch-backup-" + token
    cmd = [args.binary, "checkpoint-files", "-runtime", args.runtime, "-spool", args.spool,
           "-capture", str(stage)]
    with subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as bolts:
        try:
            metadata = json.loads(bolts.stdout.readline())
            require(metadata["Spool"]["Endpoint"] == endpoint and not metadata["Spool"]["Mismatch"],
                    "spool and source do not establish one healthy destination identity")
            write(stage / "telemetry.db.initialized", b"")
            start_warehouse(name, volume)
            try:
                ddl = schema(name, metadata["Spool"]["TableUUID"])
                logical = warehouse_digest(name)
                sql(name, f"BACKUP TABLE {TABLE} TO File('{WAREHOUSE}')")
                with (stage / "warehouse.zip").open("xb") as out:
                    run("docker", "exec", name, "cat", WAREHOUSE, stdout=out)
                    out.flush()
                    os.fsync(out.fileno())
                require(warehouse_digest(name) == logical, "source rows changed during capture")
            finally:
                stop_warehouse(name)
        finally:
            bolts.stdin.close()
        require(bolts.wait() == 0, "bbolt checkpoint failed")
    manifest = {"format": 1, "id": token, "created_ns": time.time_ns(), "binding": metadata,
                "normalizer_image": normalizer, "clickhouse_version": VERSION,
                "clickhouse_image": image_id(IMAGE), "ddl": ddl, "logical": logical,
                "files": {file: digest(stage / file) for file in FILES}}
    write(stage / "manifest.json", encode(manifest))
    final = root / token
    final.mkdir(mode=0o700)
    for file in (*FILES, "manifest.json"):
        (stage / file).rename(final / file)
    write(final / "sealed", b"")
    syncdir(final)
    syncdir(root)
    stage.rmdir()
    print(final)


def sealed(path):
    path = private(path)
    require(CHECKPOINT_ID.fullmatch(path.name) and set(p.name for p in path.iterdir()) ==
            {*FILES, "manifest.json", "sealed"}, "incomplete or unsealed checkpoint")
    require(digest(path / "sealed")["bytes"] == 0, "invalid completion marker")
    raw = path / "manifest.json"
    checksum = digest(raw)
    require(checksum["bytes"] <= 1 << 20, "oversized manifest")
    manifest = json.loads(raw.read_bytes())
    require(manifest["format"] == 1 and manifest["id"] == path.name and set(manifest["files"]) == set(FILES),
            "checkpoint manifest does not identify this bundle")
    for file in FILES:
        require(digest(path / file) == manifest["files"][file], f"corrupt component: {file}")
    return path, manifest, checksum


def publish(args):
    bundle, manifest, checksum = sealed(args.bundle)
    catalog = private(args.catalog)
    require(not catalog.is_relative_to(bundle.parent) and not bundle.is_relative_to(catalog),
            "catalog needs a separately protected directory")
    entry = encode({"manifest": checksum, "created_ns": manifest["created_ns"],
                    "uuid": manifest["binding"]["Spool"]["TableUUID"]})
    scratch = catalog / (".publish-" + uuid.uuid4().hex)
    write(scratch, entry)
    try:
        os.link(scratch, catalog / (bundle.name + ".json"))
        syncdir(catalog)
    finally:
        scratch.unlink()
        syncdir(catalog)


def restore(args):
    bundle, manifest, checksum = sealed(args.bundle)
    catalog = private(args.catalog)
    entry = json.loads((catalog / (bundle.name + ".json")).read_bytes())
    original = manifest["binding"]["Spool"]
    require(entry == {"manifest": checksum, "created_ns": manifest["created_ns"], "uuid": original["TableUUID"]},
            "catalog does not authenticate this checkpoint")
    for record in catalog.glob("*.json"):
        candidate = json.loads(record.read_bytes())
        require(args.allow_stale or candidate["uuid"] != entry["uuid"] or candidate["created_ns"] <= entry["created_ns"],
                "stale checkpoint")
    require(manifest["clickhouse_version"] == VERSION and manifest["clickhouse_image"] == image_id(IMAGE),
            "incompatible ClickHouse release or image")
    require(image_id(manifest["normalizer_image"]) == manifest["normalizer_image"],
            "original normalizer image unavailable")
    require(TABLE_UUID.fullmatch(original["TableUUID"]) and original["Endpoint"] and not original["Mismatch"],
            "invalid original destination binding")
    root = private(args.root)
    token = uuid.uuid4().hex
    target = root / ("investigation-" + token)
    target.mkdir(mode=0o700)
    for file in ("runtime.db", "telemetry.db"):
        write(target / (file + FENCE), encode({"checkpoint": bundle.name, "mode": "investigation"}))
    syncdir(target)
    for file in FILES:
        with (bundle / file).open("rb") as source, (target / file).open("xb") as destination:
            shutil.copyfileobj(source, destination, length=1 << 20)
            destination.flush()
            os.fsync(destination.fileno())
        require(digest(target / file) == manifest["files"][file], f"artifact changed during staging: {file}")
    for file in ("runtime.db", "telemetry.db"):
        (target / file).chmod(0o400)
    metadata = json.loads(get(args.binary, "checkpoint-files", "-runtime", str(target / "runtime.db"),
                              "-spool", str(target / "telemetry.db")))
    require(metadata == manifest["binding"], "restored bbolt checkpoints differ from manifest")
    name = "causalatch-restore-" + token
    volume = "causalatch-investigation-" + token
    run("docker", "volume", "create", "--label", "causalatch.checkpoint=investigation", volume, stdout=subprocess.DEVNULL)
    start_warehouse(name, volume)
    try:
        sql(name, "CREATE DATABASE causalatch ENGINE=Atomic")
        # Use the authenticated DDL and ask the server to compare it with the
        # native backup definition before inserting into the precreated table.
        sql(name, manifest["ddl"])
        require(schema(name, original["TableUUID"]) == manifest["ddl"], "restored schema mismatch")
        with (target / "warehouse.zip").open("rb") as archive:
            run("docker", "exec", "-i", "--user", "clickhouse", name, "sh", "-c",
                "umask 077; cat > /var/lib/clickhouse/user_files/checkpoint.zip", stdin=archive)
        sql(name, f"RESTORE TABLE {TABLE} FROM File('{WAREHOUSE}') SETTINGS "
                  "create_table='must exist',allow_non_empty_tables=0,allow_different_table_def=0")
        require(schema(name, original["TableUUID"]) == manifest["ddl"], "restored destination changed")
        require(warehouse_digest(name) == manifest["logical"], "restored logical rows differ")
    finally:
        stop_warehouse(name)
    write(target / "investigation.json", encode({"mode": "investigation-only", "checkpoint": bundle.name,
                                                 "warehouse_volume": volume, "binding": original}))
    syncdir(target)
    syncdir(root)
    print(target)


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="operation", required=True)
    args_by_op = {
        "backup": ("root", "binary", "runtime", "spool", "project"),
        "publish": ("bundle", "catalog"),
        "restore": ("root", "binary", "bundle", "catalog"),
    }
    for mode, options in args_by_op.items():
        command = commands.add_parser(mode)
        for option in options:
            command.add_argument("--" + option, required=True)
        if mode == "restore":
            command.add_argument("--allow-stale", action="store_true")
    commands.add_parser("activate", help="report writable activation support")
    args = parser.parse_args()
    if args.operation == "activate":
        parser.error("writable promotion unsupported: this workflow cannot prove exclusive source and producer ownership")
    try:
        if args.operation != "publish":
            local_docker()
        {"backup": capture, "restore": restore, "publish": publish}[args.operation](args)
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as err:
        parser.exit(1, f"checkpoint: {err}\n")


if __name__ == "__main__":
    main()
