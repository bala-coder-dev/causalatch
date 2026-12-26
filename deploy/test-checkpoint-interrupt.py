"""Kill disposable restore processes at real filesystem and Docker boundaries."""

import json
import os
import shutil
import signal
import subprocess
import sys
import uuid
from contextlib import contextmanager
from pathlib import Path
from types import SimpleNamespace

import checkpoint
import checkpoint_resources as resources


def kill():
    os.kill(os.getpid(), signal.SIGKILL)


def interrupt_after(module, name, predicate):
    original = getattr(module, name)

    def wrapped(*args, **kwargs):
        result = original(*args, **kwargs)
        if predicate(args):
            kill()
        return result

    setattr(module, name, wrapped)


def fixture(stage, bundle, catalog, root, binary):
    if stage == "stage":
        original = checkpoint.new_operation

        @contextmanager
        def interrupted(*args):
            with original(*args) as op:
                kill()
                yield op

        checkpoint.new_operation = interrupted
    elif stage == "first-copy":
        interrupt_after(shutil, "copyfileobj", lambda _: True)
    elif stage == "validated-bbolt":
        interrupt_after(checkpoint, "get", lambda a: a[1:2] == ("checkpoint-files",))
    elif stage in ("warehouse", "scratch"):
        interrupt_after(checkpoint, "create_volume", lambda a: a[2] == stage)
    elif stage == "container":
        interrupt_after(checkpoint, "run", lambda a: a[:2] == ("docker", "run"))
    elif stage == "ready":
        interrupt_after(checkpoint, "start_warehouse", lambda _: True)
    elif stage in ("database", "schema", "native-restore"):
        statement = {"database": "CREATE DATABASE", "schema": "CREATE TABLE", "native-restore": "RESTORE TABLE"}[stage]
        interrupt_after(checkpoint, "sql", lambda a: a[1].startswith(statement))
    elif stage == "archive-copy":
        interrupt_after(checkpoint, "run", lambda a: a[:3] == ("docker", "exec", "-i"))
    elif stage == "logical-validation":
        interrupt_after(checkpoint, "warehouse_digest", lambda _: True)
    elif stage == "stopped":
        interrupt_after(checkpoint, "stop_warehouse", lambda _: True)
    elif stage == "before-publication":
        resources.Operation.publish = lambda _: kill()
    elif stage == "published":
        interrupt_after(resources.Operation, "publish", lambda _: True)
    else:
        raise ValueError(stage)
    checkpoint.restore(SimpleNamespace(bundle=bundle, catalog=catalog, root=root, binary=binary, allow_stale=False))


def cli(root, token, apply=False):
    command = [sys.executable, "-B", "deploy/checkpoint.py", "cleanup", "--root", str(root), "--id", token]
    return subprocess.run(command + (["--apply"] if apply else []), capture_output=True, text=True, timeout=45)


def result(process):
    assert process.returncode == 0, process.stderr
    value = json.loads(process.stdout)
    return value["containers"], value["volumes"], value["staging_directories"]


def denied(root, token, reason):
    process = cli(root, token, True)
    assert process.returncode != 0 and reason in process.stderr, process.stderr


def child_fault(root, stage, *args):
    previous = set(root.glob(resources.OWNER_PREFIX + "*"))
    child = subprocess.run([sys.executable, "-B", __file__, "fixture", stage, *args],
                           capture_output=True, text=True, timeout=120)
    assert child.returncode == -signal.SIGKILL, child.stdout + child.stderr
    [new] = set(root.glob(resources.OWNER_PREFIX + "*")) - previous
    return new.name.removeprefix(resources.OWNER_PREFIX)


def guard_checks(root):
    image = checkpoint.image_id(checkpoint.IMAGE)
    with resources.new_operation(root, "restore", image) as active:
        denied(root, active.token, "operation is active")
        assert active.stage.is_dir()
    assert result(cli(root, active.token, True)) == (0, 0, 1)

    with resources.new_operation(root, "restore", image) as foreign:
        resources.run("docker", "volume", "create", "--label", "rel2.fixture=foreign", foreign.warehouse,
                      stdout=subprocess.DEVNULL)
    try:
        denied(root, foreign.token, "ownership labels do not match")
        assert foreign.stage.is_dir() and resources.volume_info(foreign.warehouse)["Labels"]["rel2.fixture"] == "foreign"
    finally:
        resources.run("docker", "volume", "rm", foreign.warehouse, stdout=subprocess.DEVNULL)
    assert result(cli(root, foreign.token, True)) == (0, 0, 1)

    for issue in ("missing-label", "unexpected-label"):
        with resources.new_operation(root, "restore", image) as labeled:
            labels = labeled.labels("warehouse")
            if issue == "missing-label":
                del labels["causalatch.checkpoint.resource"]
            else:
                labels["causalatch.checkpoint.unexpected"] = "foreign"
            flags = [part for key, value in labels.items() for part in ("--label", f"{key}={value}")]
            resources.run("docker", "volume", "create", *flags, labeled.warehouse, stdout=subprocess.DEVNULL)
        try:
            denied(root, labeled.token, "ownership labels do not match")
            assert labeled.stage.is_dir() and resources.volume_info(labeled.warehouse)["Labels"] == labels
        finally:
            resources.run("docker", "volume", "rm", labeled.warehouse, stdout=subprocess.DEVNULL)
        assert result(cli(root, labeled.token, True)) == (0, 0, 1)

    for issue in ("wrong-mount", "additional-mount", "unexpected-config"):
        with resources.new_operation(root, "restore", image) as mounted:
            resources.create_volume(mounted, mounted.scratch, "scratch")
            resources.create_volume(mounted, mounted.warehouse, "warehouse")
            data = mounted.scratch if issue == "wrong-mount" else mounted.warehouse
            mounts = [(resources.DATA_MOUNT, data), *((path, mounted.scratch) for path in resources.SCRATCH_MOUNTS)]
            if issue == "additional-mount":
                mounts.append(("/unexpected", mounted.scratch))
            flags = [part for target, source in mounts for part in ("--mount", f"type=volume,source={source},target={target}")]
            skip_user_setup = "0" if issue == "unexpected-config" else "1"
            worker = resources.get("docker", "create", "--name", mounted.container, "--network", "none", "--restart", "no",
                                   "--memory", str(resources.WORKER_MEMORY), *mounted.label_args("worker"), *flags,
                                   "-e", f"CLICKHOUSE_SKIP_USER_SETUP={skip_user_setup}",
                                   image, *resources.WORKER_COMMAND)
        try:
            reason = "image or command does not match" if issue == "unexpected-config" else "mount topology does not match"
            denied(root, mounted.token, reason)
            assert resources.inspect_one("container", worker)["Id"] == worker
            assert mounted.stage.is_dir() and resources.volume_info(mounted.warehouse) is not None
        finally:
            resources.run("docker", "rm", worker, stdout=subprocess.DEVNULL)
        assert result(cli(root, mounted.token, True)) == (0, 2, 1)

    with resources.new_operation(root, "restore", image) as attached:
        resources.create_volume(attached, attached.warehouse, "warehouse")
    holder = resources.get("docker", "create", "--network", "none", "--entrypoint", "/bin/true",
                           "--mount", f"type=volume,source={attached.warehouse},target=/var/lib/clickhouse", checkpoint.IMAGE)
    try:
        denied(root, attached.token, "attached to another container")
        assert attached.stage.is_dir() and resources.volume_info(attached.warehouse) is not None
    finally:
        resources.run("docker", "rm", "-v", holder, stdout=subprocess.DEVNULL)
    assert result(cli(root, attached.token, True)) == (0, 1, 1)
    print("active owner, missing and unexpected labels, incorrect and extra mounts, unexpected worker configuration, and foreign attachments protected", flush=True)

    source = "causalatch-rel2-borrowed-" + uuid.uuid4().hex
    resources.run("docker", "volume", "create", "--label", "rel2.fixture=borrowed", source, stdout=subprocess.DEVNULL)
    try:
        with resources.new_operation(root, "backup", image, resources.volume_identity(resources.volume_info(source))) as abandoned:
            checkpoint.start_warehouse(abandoned, source)
        assert result(cli(root, abandoned.token, True)) == (1, 1, 1)
        assert resources.volume_info(source)["Labels"]["rel2.fixture"] == "borrowed"
        assert result(cli(root, abandoned.token, True)) == (0, 0, 0)
    finally:
        resources.run("docker", "volume", "rm", source, stdout=subprocess.DEVNULL)
    print("backup cleanup removed its worker and scratch, preserving the borrowed source volume", flush=True)


def main(bundle, catalog, root, binary):
    root = Path(root)
    guard_checks(root)
    boundaries = {
        "stage": (0, 0, 1), "first-copy": (0, 0, 1), "validated-bbolt": (0, 0, 1),
        "warehouse": (0, 1, 1), "scratch": (0, 2, 1), "container": (1, 2, 1), "ready": (1, 2, 1),
        "database": (1, 2, 1), "schema": (1, 2, 1), "archive-copy": (1, 2, 1),
        "native-restore": (1, 2, 1), "logical-validation": (1, 2, 1), "stopped": (0, 1, 1),
        "before-publication": (0, 1, 1),
    }
    for step, expected in boundaries.items():
        token = child_fault(root, step, bundle, catalog, str(root), binary)
        before = result(cli(root, token))
        assert before == expected, (step, before, expected)
        if step == "container":
            child = subprocess.run([sys.executable, "-B", __file__, "interrupt-cleanup", str(root), token],
                                   capture_output=True, text=True, timeout=45)
            assert child.returncode == -signal.SIGKILL, child.stderr
            assert result(cli(root, token)) == (0, 2, 1)
            assert result(cli(root, token, True)) == (0, 2, 1)
        else:
            assert result(cli(root, token, True)) == before
        after = result(cli(root, token, True))
        assert after == (0, 0, 0), (step, after)
        print(f"{step}: containers/volumes/stages {before} -> {after}", flush=True)

    token = child_fault(root, "published", bundle, catalog, str(root), binary)
    completed = root / ("investigation-" + token)
    record = json.loads((completed / "investigation.json").read_bytes())
    volume = record["warehouse_volume"]
    denied(root, token, "result exists")
    assert resources.volume_info(volume) is not None and (completed / "runtime.db").stat().st_size > 0
    # The completed fixture belongs to this test. The production cleanup
    # command deliberately has no option to delete a published investigation.
    resources.run("docker", "volume", "rm", volume, stdout=subprocess.DEVNULL)
    print("published investigation and its volume survived cleanup refusal", flush=True)


if __name__ == "__main__":
    if sys.argv[1] == "fixture":
        fixture(*sys.argv[2:])
    elif sys.argv[1] == "interrupt-cleanup":
        interrupt_after(resources, "run", lambda a: a[:2] == ("docker", "rm"))
        resources.cleanup(SimpleNamespace(root=sys.argv[2], id=sys.argv[3], apply=True))
    else:
        main(*sys.argv[1:])
