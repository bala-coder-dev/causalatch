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
OWNER_PREFIX = ".checkpoint-operation-"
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
    def __init__(self, root, token, kind):
        self.root, self.token, self.kind = root, token, kind
        self.directory = root / (OWNER_PREFIX + token)
        self.stage = self.directory / "stage"
        self.container = ("causalatch-restore-" if kind == "restore" else "causalatch-backup-") + token
        self.scratch = "causalatch-checkpoint-scratch-" + token
        self.warehouse = "causalatch-investigation-" + token if kind == "restore" else None
        self.final = root / (("investigation-" if kind == "restore" else "") + token)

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
def new_operation(root, kind):
    op = Operation(private(root), uuid.uuid4().hex, kind)
    op.directory.mkdir(mode=0o700)
    syncdir(op.root)
    with (op.directory / "owner.json").open("xb") as stream, held_owner(stream):
        stream.write(encode({"format": 1, "id": op.token, "kind": kind}))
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
        require(stat.S_ISREG(info.st_mode) and info.st_size <= 1024, "invalid checkpoint ownership record")
        record = json.loads(stream.read(1025))
        require(isinstance(record, dict), "invalid checkpoint ownership record")
        kind = record.get("kind")
        require(kind in ("backup", "restore") and record == {"format": 1, "id": token, "kind": kind},
                "invalid checkpoint ownership record")
        yield Operation(root, token, kind)


def volume_info(name):
    names = get("docker", "volume", "ls", "--quiet", "--filter", "name=" + name).splitlines()
    if name in names:
        return json.loads(get("docker", "volume", "inspect", name))[0]
    return None


def check_labels(actual, op, resource):
    expected = op.labels(resource)
    require(actual is not None and all(actual.get(key) == value for key, value in expected.items()),
            f"checkpoint {resource} ownership labels do not match")


def create_volume(op, name, resource):
    require(volume_info(name) is None, f"checkpoint {resource} volume already exists")
    run("docker", "volume", "create", *op.label_args(resource), name, stdout=subprocess.DEVNULL)
    info = volume_info(name)
    require(info is not None, f"checkpoint {resource} volume was not allocated")
    check_labels(info.get("Labels"), op, resource)


def remove_scratch(op):
    info = volume_info(op.scratch)
    if info is not None:
        check_labels(info.get("Labels"), op, "scratch")
        run("docker", "volume", "rm", op.scratch, stdout=subprocess.DEVNULL)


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

    containers = get("docker", "container", "ls", "--all", "--no-trunc", "--format", "{{.ID}} {{.Names}}",
                     "--filter", "name=" + op.container).splitlines()
    matched = [row.split()[0] for row in containers if row.split()[-1] == op.container]
    require(len(matched) <= 1, "ambiguous checkpoint container")
    container_id = matched[0] if matched else None
    if container_id:
        container = json.loads(get("docker", "container", "inspect", container_id))[0]
        check_labels(container["Config"].get("Labels"), op, "worker")
        mounts = {mount["Destination"]: mount.get("Name") for mount in container["Mounts"]}
        require(container["HostConfig"]["NetworkMode"] == "none" and
                container["HostConfig"]["RestartPolicy"]["Name"] == "no" and
                mounts.get("/var/lib/clickhouse/user_files") == op.scratch and
                mounts.get("/var/log/clickhouse-server") == op.scratch and
                (op.warehouse is None or mounts.get("/var/lib/clickhouse") == op.warehouse),
                "checkpoint container mounts or isolation do not match")

    volumes = []
    for name, resource in ((op.scratch, "scratch"), (op.warehouse, "warehouse")):
        if name is None:
            continue
        info = volume_info(name)
        if info is None:
            continue
        check_labels(info.get("Labels"), op, resource)
        holders = get("docker", "container", "ls", "--all", "--no-trunc", "--quiet", "--filter", "volume=" + name)
        require(set(holders.splitlines()) <= ({container_id} if container_id else set()),
                f"checkpoint {resource} volume is attached to another container")
        volumes.append(name)

    if apply:
        if container_id:
            if container["State"]["Running"]:
                run("docker", "stop", "--time", "15", container_id, stdout=subprocess.DEVNULL)
            run("docker", "rm", container_id, stdout=subprocess.DEVNULL)
        for volume in volumes:
            run("docker", "volume", "rm", volume, stdout=subprocess.DEVNULL)
        if staged is not None:
            for path in staged:
                path.unlink()
            op.stage.rmdir()
            syncdir(op.directory)
    return {"id": op.token, "applied": apply, "containers": int(container_id is not None),
            "volumes": len(volumes), "staging_directories": int(staged is not None)}


def cleanup(args):
    with existing_operation(args.root, args.id) as op:
        print(json.dumps(reclaim(op, args.apply), sort_keys=True))
