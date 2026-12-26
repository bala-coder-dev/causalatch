"""Exercise the real ownership journal on ext4 across guest power cuts."""

import os
import time
from pathlib import Path

import checkpoint_resources as resources


def wait_for_power_cut(marker):
    print(marker, flush=True)
    while True:
        time.sleep(1)


def main():
    mode = os.environ["CAUSALATCH_GUEST_STAGE"]
    root = Path("/disk/checkpoints")
    if mode == "checkpoint-interrupt":
        root.mkdir(mode=0o700)
        resources.syncdir(root.parent)
        protected = root / "independent-evidence"
        resources.write(protected, b"preserve")
        with resources.new_operation(root, "restore", "sha256:" + "1" * 64) as op:
            resources.write(op.stage / "runtime.db", b"discardable fixture")
            resources.syncdir(op.stage)
            wait_for_power_cut("CAUSALATCH_GUEST_CUT_checkpoint")

    [directory] = root.glob(resources.OWNER_PREFIX + "*")
    token = directory.name.removeprefix(resources.OWNER_PREFIX)
    assert (root / "independent-evidence").read_bytes() == b"preserve"
    # No Docker daemon is present in this guest. Real container and volume
    # ownership and deletion are exercised in the separate Compose matrix.
    resources.get = lambda *_: ""
    with resources.existing_operation(root, token) as op:
        if mode == "checkpoint-cleanup":
            assert (op.stage / "runtime.db").read_bytes() == b"discardable fixture"
            assert resources.reclaim(op, False)["staging_directories"] == 1
            syncdir = resources.syncdir

            def interrupt_after_remove(path):
                syncdir(path)
                if path == op.directory:
                    wait_for_power_cut("CAUSALATCH_GUEST_CUT_checkpoint-cleanup")

            resources.syncdir = interrupt_after_remove
            resources.reclaim(op, True)
            raise AssertionError("cleanup did not reach its synced interruption boundary")
        assert mode == "checkpoint-recover"
        assert resources.reclaim(op, True)["staging_directories"] == 0
        assert not op.stage.exists()
        assert (op.directory / "owner.json").is_file()
    print("CAUSALATCH_GUEST_OK_checkpoint-recover", flush=True)


if __name__ == "__main__":
    main()
