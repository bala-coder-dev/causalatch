"""Durable ownership and explicit reclamation for local checkpoints."""

from contextlib import ExitStack, contextmanager
from contextvars import ContextVar
import json
import os
import re
import stat
import subprocess
import sys
import uuid
from pathlib import Path

CHECKPOINT_ID = re.compile(r"[0-9a-f]{32}\Z")
IMAGE_ID = re.compile(r"sha256:[0-9a-f]{64}\Z")
CONTAINER_ID = re.compile(r"[0-9a-f]{64}\Z")
VOLUME_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]*\Z")
OWNER_PREFIX = ".checkpoint-operation-"
DATA_MOUNT = "/var/lib/clickhouse"
SCRATCH_MOUNTS = (DATA_MOUNT + "/user_files", "/var/log/clickhouse-server")
WORKER_COMMAND = ["--", "--backups.allowed_path=" + SCRATCH_MOUNTS[0]]
WORKER_MEMORY = 2 << 30
VOLUME_FIELDS = ("Name", "Driver", "Scope", "Mountpoint", "CreatedAt")
STAGED_FILES = {"runtime.db", "telemetry.db", "telemetry.db.initialized", "warehouse.zip", "manifest.json", "sealed",
                "investigation.json", "runtime.db.checkpoint-fence", "telemetry.db.checkpoint-fence"}
owner_fd = ContextVar("checkpoint_owner_fd", default=None)


def require(condition, message):
    if not condition:
        raise ValueError(message)


def inherited_owner():
    fd = owner_fd.get()
    return {} if fd is None else {"pass_fds": (fd,)}


def run(*args, **kwargs):
    return subprocess.run(args, check=True, timeout=600, **inherited_owner(), **kwargs)


def get(*args):
    return run(*args, stdout=subprocess.PIPE, text=True).stdout.strip()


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


class Operation:
    def __init__(self, root, record):
        self.root, self.record = root, record
        self.token, self.kind = record["id"], record["kind"]
        self.directory = root / (OWNER_PREFIX + self.token)
        self.stage = self.directory / "stage"
        self.container = record["container"]
        self.scratch = record["scratch_volume"]
        self.warehouse = record["investigation_volume"]
        self.source = record["source_warehouse"]
        self.image = record["image_id"]
        self.final = root / (("investigation-" if self.kind == "restore" else "") + self.token)

    def labels(self, resource):
        return {"causalatch.checkpoint.id": self.token, "causalatch.checkpoint.kind": self.kind,
                "causalatch.checkpoint.resource": resource}

    def label_args(self, resource):
        return [part for key, value in self.labels(resource).items() for part in ("--label", f"{key}={value}")]

    def publish(self):
        require(not os.path.lexists(self.final), "checkpoint result already exists")
        syncdir(self.stage)
        self.stage.rename(self.final)
        syncdir(self.directory)
        syncdir(self.root)


def ownership_record(token, kind, image, source):
    require(kind in ("backup", "restore") and isinstance(image, str) and IMAGE_ID.fullmatch(image),
            "invalid checkpoint operation or image identity")
    if kind == "backup":
        require(isinstance(source, dict) and set(source) == set(VOLUME_FIELDS) and
                all(isinstance(value, str) and value for value in source.values()) and
                source["Driver"] == "local" and source["Scope"] == "local" and
                VOLUME_NAME.fullmatch(source["Name"]) and source["Mountpoint"].startswith("/"),
                "invalid borrowed source volume identity")
    else:
        require(source is None, "restore must not have a borrowed source volume")
    scratch = "causalatch-checkpoint-scratch-" + token
    require(source is None or source["Name"] != scratch, "borrowed source cannot also be checkpoint scratch")
    return {"format": 2, "id": token, "kind": kind, "image_id": image,
            "source_warehouse": source, "scratch_volume": scratch,
            "container": ("causalatch-restore-" if kind == "restore" else "causalatch-backup-") + token,
            "investigation_volume": "causalatch-investigation-" + token if kind == "restore" else None}


def unique_fields(items):
    items = list(items)
    fields = dict(items)
    require(len(fields) == len(items), "duplicate fields in checkpoint metadata")
    return fields


@contextmanager
def held_owner(stream):
    import fcntl

    try:
        fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError as err:
        raise ValueError("checkpoint operation is active") from err
    token = owner_fd.set(stream.fileno())
    try:
        yield
    finally:
        owner_fd.reset(token)
        # Closing the descriptor releases the lock. A child with an inherited
        # descriptor must finish before another process can reclaim resources.


@contextmanager
def new_operation(root, kind, image, source=None):
    op = Operation(private(root), ownership_record(uuid.uuid4().hex, kind, image, source))
    op.directory.mkdir(mode=0o700)
    syncdir(op.root)
    with (op.directory / "owner.json").open("xb") as stream, held_owner(stream):
        os.fchmod(stream.fileno(), 0o600)
        stream.write(encode(op.record))
        stream.flush()
        os.fsync(stream.fileno())
        syncdir(op.directory)
        op.stage.mkdir(mode=0o700)
        syncdir(op.directory)
        print(f"checkpoint {kind} operation {op.token}", file=sys.stderr, flush=True)
        yield op


@contextmanager
def existing_operation(root, token):
    require(CHECKPOINT_ID.fullmatch(token), "invalid checkpoint operation ID")
    root = private(root)
    directory = private(root / (OWNER_PREFIX + token))
    path = directory / "owner.json"
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream, held_owner(stream):
        info = os.fstat(stream.fileno())
        require(stat.S_ISREG(info.st_mode) and info.st_mode & 0o077 == 0 and info.st_nlink == 1 and
                info.st_size <= 4096, "invalid checkpoint ownership record")
        record = json.loads(stream.read(4097), object_pairs_hook=unique_fields)
        require(isinstance(record, dict) and type(record.get("format")) is int and record["format"] == 2 and
                record.get("id") == token, "invalid checkpoint ownership record")
        expected = ownership_record(token, record.get("kind"), record.get("image_id"), record.get("source_warehouse"))
        require(record == expected, "invalid checkpoint ownership record")
        yield Operation(root, record)


def volume_info(name):
    names = get("docker", "volume", "ls", "--quiet", "--filter", "name=" + name).splitlines()
    require(names.count(name) <= 1, "ambiguous checkpoint volume listing")
    if name not in names:
        return None
    info = inspect_one("volume", name)
    require(info.get("Name") == name, "checkpoint volume identity does not match inspection")
    return info


def inspect_one(resource, identity):
    records = json.loads(get("docker", resource, "inspect", identity), object_pairs_hook=unique_fields)
    require(isinstance(records, list) and len(records) == 1 and isinstance(records[0], dict),
            f"ambiguous checkpoint {resource} inspection")
    return records[0]


def check_labels(actual, op, resource, inherited=None):
    inherited = inherited or {}
    require(not any(key == "causalatch.checkpoint" or key.startswith("causalatch.checkpoint.") for key in inherited),
            "checkpoint worker image supplies unexpected ownership labels")
    require(actual == inherited | op.labels(resource),
            f"checkpoint {resource} ownership labels do not match")


def volume_identity(info):
    require(info is not None and info.get("Driver") == "local" and info.get("Scope") == "local" and
            info.get("Options") in (None, {}) and all(isinstance(info.get(key), str) and info[key] for key in VOLUME_FIELDS)
            and info["Mountpoint"].startswith("/"), "unexpected checkpoint volume configuration")
    return {key: info[key] for key in VOLUME_FIELDS}


def inspect_source(op):
    source = volume_identity(volume_info(op.source["Name"])) if op.source is not None else None
    require(source == op.source, "borrowed source volume identity changed")
    return source


def create_volume(op, name, resource):
    require(volume_info(name) is None, f"checkpoint {resource} volume already exists")
    run("docker", "volume", "create", *op.label_args(resource), name, stdout=subprocess.DEVNULL)
    info = volume_info(name)
    volume_identity(info)
    check_labels(info.get("Labels"), op, resource)


def inspect_worker(op, identity, expected_mounts):
    container = inspect_one("container", identity)
    require(container.get("Id") == identity and container.get("Name") == "/" + op.container,
            "checkpoint container identity does not match inspection")
    image = inspect_one("image", op.image)
    config, image_config = container["Config"], image["Config"]
    env = unique_fields(entry.split("=", 1) for entry in config.get("Env") or [])
    expected_env = unique_fields(entry.split("=", 1) for entry in image_config.get("Env") or [])
    expected_env["CLICKHOUSE_SKIP_USER_SETUP"] = "1"
    require(image.get("Id") == op.image and container.get("Image") == op.image and
            config.get("Image") == op.image and config.get("Cmd") == WORKER_COMMAND and
            config.get("Entrypoint") == image_config.get("Entrypoint") and config.get("User") == image_config.get("User")
            and env == expected_env,
            "checkpoint container image or command does not match")
    check_labels(config.get("Labels"), op, "worker", image_config.get("Labels"))

    mounts = container["Mounts"]
    require(isinstance(mounts, list) and len(mounts) == len(expected_mounts), "checkpoint container mount topology does not match")
    seen = set()
    for mount in mounts:
        path = mount.get("Destination")
        volume = expected_mounts.get(path)
        require(volume is not None and path not in seen and mount.get("Type") == "volume" and
                mount.get("Name") == volume["Name"] and mount.get("Source") == volume["Mountpoint"] and
                mount.get("Driver") == volume["Driver"] and mount.get("RW") is True and not mount.get("Propagation"),
                "checkpoint container mount topology does not match")
        seen.add(path)

    host = container["HostConfig"]
    require(host.get("NetworkMode") == "none" and host.get("RestartPolicy") == {"Name": "no", "MaximumRetryCount": 0}
            and host.get("Memory") == WORKER_MEMORY and host.get("Privileged") is False
            and not any(host.get(key) for key in ("PortBindings", "PublishAllPorts", "Binds", "Devices", "VolumesFrom", "Tmpfs", "CapAdd"))
            and set(container["NetworkSettings"]["Networks"]) <= {"none"}
            and type(container["State"].get("Running")) is bool,
            "unexpected checkpoint container configuration")
    return container


def inspect_resources(op):
    sources = {path: None for path in (DATA_MOUNT, *SCRATCH_MOUNTS)}
    sources[DATA_MOUNT] = inspect_source(op)
    volumes = {}
    containers = get("docker", "container", "ls", "--all", "--no-trunc", "--format", "{{.ID}} {{.Names}}",
                     "--filter", "name=" + op.container).splitlines()
    matched = []
    for row in containers:
        columns = row.split()
        require(len(columns) == 2 and CONTAINER_ID.fullmatch(columns[0]), "invalid checkpoint container listing")
        if columns[1] == op.container:
            matched.append(columns[0])
    require(len(matched) <= 1, "ambiguous checkpoint container")
    for name, resource, paths in ((op.scratch, "scratch", SCRATCH_MOUNTS), (op.warehouse, "warehouse", (DATA_MOUNT,))):
        if name is None:
            continue
        info = volume_info(name)
        if info is None:
            continue
        identity = volume_identity(info)
        check_labels(info.get("Labels"), op, resource)
        holders = get("docker", "container", "ls", "--all", "--no-trunc", "--quiet", "--filter", "volume=" + name)
        require(set(holders.splitlines()) <= set(matched), f"checkpoint {resource} volume is attached to another container")
        for path in paths:
            sources[path] = identity
        volumes[name] = info
    return inspect_worker(op, matched[0], sources) if matched else None, volumes


def remove_worker(container):
    identity = container["Id"]
    if container["State"]["Running"]:
        run("docker", "stop", "--time", "15", identity, stdout=subprocess.DEVNULL)
    run("docker", "rm", identity, stdout=subprocess.DEVNULL)


def remove_volume(name, expected):
    actual = volume_info(name)
    if actual is None:
        return
    require(actual == expected, "checkpoint volume configuration changed during cleanup")
    run("docker", "volume", "rm", name, stdout=subprocess.DEVNULL)


def stop_warehouse(op):
    container, volumes = inspect_resources(op)
    require(container is not None and op.scratch in volumes, "checkpoint warehouse resources are missing")
    remove_worker(container)
    remove_volume(op.scratch, volumes[op.scratch])


def reclaim(op, apply):
    import fcntl

    # A result at the public path is preserved even when its marker is
    # malformed or an operator has another process reading it.
    require(not os.path.lexists(op.final), "checkpoint result exists; cleanup will not remove it")
    with ExitStack() as files:
        staged = None
        if os.path.lexists(op.stage):
            private(op.stage)
            require(not op.stage.is_mount(), "checkpoint stage is mounted")
            staged = list(op.stage.iterdir())
            for path in staged:
                info = path.lstat()
                require(path.name in STAGED_FILES and stat.S_ISREG(info.st_mode) and info.st_nlink == 1,
                        "checkpoint stage contains an unexpected file")
                fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
                stream = files.enter_context(os.fdopen(fd, "rb"))
                require(os.path.samestat(info, os.fstat(fd)), "checkpoint staging file was replaced")
                try:
                    fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError as err:
                    raise ValueError("checkpoint staging file is in use") from err
        return reclaim_resources(op, apply, staged)


def reclaim_resources(op, apply, staged):
    container, volumes = inspect_resources(op)
    if apply:
        if container is not None:
            remove_worker(container)
        for volume in sorted(volumes):
            remove_volume(volume, volumes[volume])
        if staged is not None:
            for path in staged:
                path.unlink()
            op.stage.rmdir()
            syncdir(op.directory)
    return {"id": op.token, "applied": apply, "containers": int(container is not None),
            "volumes": len(volumes), "staging_directories": int(staged is not None)}


def cleanup(args):
    with existing_operation(args.root, args.id) as op:
        print(json.dumps(reclaim(op, args.apply), sort_keys=True))
