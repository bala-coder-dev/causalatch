#!/bin/bash
set -euo pipefail
root=$(mktemp -d)
evidence=$CHECKPOINT_TEST_OUTPUT
mkdir -p "$evidence"
project=causalatch-checkpoint-ci
db=$project-clickhouse-1
normalizer=$project-normalizer-1
mkdir -m 0700 "$root"/{spool,archives,catalog,restored}
sudo chown 65532:65532 "$root/spool"
export CAUSALATCH_DURABLE_FIXTURES="$root/credentials"
sh deploy/test-durable-compose.sh configure
export CAUSALATCH_DURABLE_USERS_FILE="$root/credentials/users.xml"
export CAUSALATCH_DURABLE_PASSWORD_FILE="$root/credentials/writer"
printf 'services:\n  normalizer:\n    volumes:\n      - "%s:/spool"\n' "$root/spool" > "$root/override.yaml"
compose=(docker compose -p "$project" -f compose.durable.yaml -f "$root/override.yaml")
target=''
mismatch_target=''
cleanup() {
  "${compose[@]}" logs --no-color > "$evidence/source.log" 2>&1 || true
  "${compose[@]}" down --volumes || true
  local restored volume
  for restored in "$target" "$mismatch_target"; do
    if [ -n "$restored" ] && sudo test -f "$restored/investigation.json"; then
      volume=$(sudo python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["warehouse_volume"])' "$restored/investigation.json")
      [[ $volume =~ ^causalatch-investigation-[0-9a-f]{32}$ ]] && docker volume rm "$volume" || true
    fi
  done
}
trap cleanup EXIT
go build -o "$root/causalatch" .
CAUSALATCH_CHECKPOINT_RUNTIME="$root/runtime.db" go test -count=1 -v . -run '^TestCheckpointRuntimeFixture$'
"${compose[@]}" up -d --build --wait --wait-timeout 120
emit() {
  local id=$1
  curl --silent --show-error --fail --retry 10 --retry-connrefused \
    -H 'Content-Type: application/json' \
    -d "{\"resourceSpans\":[{\"scopeSpans\":[{\"spans\":[{\"traceId\":\"abcdef0123456789abcdef0123456789\",\"spanId\":\"$id\",\"name\":\"chat\",\"startTimeUnixNano\":\"1700000000000000000\",\"endTimeUnixNano\":\"1700000000000000010\"}]}]}]}" \
    http://127.0.0.1:24318/v1/traces
}
emit 0000000000000001
for i in $(seq 1 30); do
  [ "$(docker exec "$db" clickhouse-client --query 'SELECT count() FROM causalatch.spans FINAL')" = 1 ] && break
  sleep 1
done
[ "$(docker exec "$db" clickhouse-client --query 'SELECT count() FROM causalatch.spans FINAL')" = 1 ]
docker stop "$db"
emit 0000000000000002
emit 0000000000000003
docker stop "$normalizer"
cp="$(command -v go)"
sudo env "PATH=$PATH" CAUSALATCH_CHECKPOINT_SPOOL="$root/spool/telemetry.db" \
  CAUSALATCH_CHECKPOINT_PENDING_ROW="$root/pending.json" "$cp" test -count=1 -v ./internal/telemetry -run '^TestCheckpointPendingFixture$'
docker start "$db"
for i in $(seq 1 30); do
  docker exec "$db" clickhouse-client --query 'SELECT 1' && break
  sleep 1
done
# The warehouse receives an INSERT while the matching batch stays pending.
sudo cat "$root/pending.json" | docker exec -i "$db" clickhouse-client --query 'INSERT INTO causalatch.spans FORMAT JSONEachRow'
original=$(docker exec "$db" clickhouse-client --query "SELECT uuid FROM system.tables WHERE database='causalatch' AND name='spans'")
checkpoint=(sudo python3 deploy/checkpoint.py)
/usr/bin/time -v -o "$evidence/backup-time.txt" "${checkpoint[@]}" backup --project "$project" --binary "$root/causalatch" \
  --runtime "$root/runtime.db" --spool "$root/spool/telemetry.db" --root "$root/archives" > "$evidence/backup-path.txt"
bundle=$(cat "$evidence/backup-path.txt")
[ "$(stat -c %u "$root/runtime.db.runtime-writer")" = "$(id -u)" ]
for service in collector normalizer clickhouse; do
  [ "$(docker inspect -f '{{.State.Running}} {{.HostConfig.RestartPolicy.Name}}' "$project-$service-1")" = "false no" ]
done
[ "$(docker inspect -f '{{len .NetworkSettings.Networks}}' "$db")" = "0" ]
if "${checkpoint[@]}" restore --bundle "$bundle" --catalog "$root/catalog" --binary "$root/causalatch" --root "$root/restored"; then
  echo 'Unpublished checkpoint was accepted' >&2
  exit 1
fi
capture_interrupt=$(sudo python3 -B - "$root" "$db" <<'PY'
import json, subprocess, sys
from pathlib import Path
sys.path.insert(0, "deploy")
import checkpoint
import checkpoint_resources as resources
root = Path(sys.argv[1])
container = checkpoint.inspect(sys.argv[2])
name = checkpoint.mounted_store(container, resources.DATA_MOUNT)["Name"]
source = resources.volume_identity(resources.volume_info(name))
with resources.new_operation(root / "archives", "backup", container["Image"], source) as op:
    process = subprocess.Popen(
        [str(root / "causalatch"), "checkpoint-files", "-runtime", str(root / "runtime.db"),
         "-spool", str(root / "spool/telemetry.db"), "-capture", str(op.stage)],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, **resources.inherited_owner(),
    )
    try:
        assert json.loads(process.stdout.readline())["Spool"]["Identities"] == 3
    finally:
        process.kill()
        process.wait()
    assert not (op.stage / "sealed").exists()
    print(op.token)
PY
)
[[ $capture_interrupt =~ ^[0-9a-f]{32}$ ]]
if "${checkpoint[@]}" publish --bundle "$root/archives/.checkpoint-operation-$capture_interrupt/stage" --catalog "$root/catalog"; then
  echo 'Interrupted capture was published' >&2
  exit 1
fi
"${checkpoint[@]}" cleanup --root "$root/archives" --id "$capture_interrupt" --apply | tee "$evidence/interrupted-backup-cleanup.txt"
"${checkpoint[@]}" publish --bundle "$bundle" --catalog "$root/catalog"
if "${checkpoint[@]}" publish --bundle "$bundle" --catalog "$root/catalog"; then
  echo 'Existing catalog entry was replaced' >&2
  exit 1
fi
/usr/bin/time -v -o "$evidence/restore-time.txt" "${checkpoint[@]}" restore --bundle "$bundle" --catalog "$root/catalog" \
  --binary "$root/causalatch" --root "$root/restored" > "$evidence/restore-path.txt"
target=$(cat "$evidence/restore-path.txt")
sudo cat "$target/investigation.json" > "$evidence/investigation.json"
sudo cat "$bundle/manifest.json" > "$evidence/manifest.json"
sudo python3 - "$target" "$bundle" "$original" <<'PY'
import json, sys
from pathlib import Path
target, bundle = map(Path, sys.argv[1:3])
restored = json.loads((target / "investigation.json").read_bytes())
manifest = json.loads((bundle / "manifest.json").read_bytes())
assert restored["binding"]["TableUUID"] == sys.argv[3]
assert restored["binding"]["Mismatch"] is False
assert restored["binding"]["OutstandingSpans"] == 2
assert restored["binding"]["Identities"] == 3
assert manifest["logical"]["rows"] == 2
assert restored["mode"] == "investigation-only"
assert (target / "telemetry.db.checkpoint-fence").is_file()
print(f"UUID preserved: {sys.argv[3]}; 2 logical rows, 3 identities, 2 outstanding spans")
PY
sudo env "PATH=$PATH" CAUSALATCH_RESTORED_RUNTIME="$target/runtime.db" \
  "$cp" test -count=1 -v . -run '^TestCheckpointRestoredRuntime$'
sudo env "PATH=$PATH" CAUSALATCH_CHECKPOINT_RESTORED_SPOOL="$target/telemetry.db" \
  "$cp" test -count=1 -v ./internal/telemetry -run '^TestCheckpointRestoredPendingRetry$'
volume=$(sudo python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["warehouse_volume"])' "$target/investigation.json")
restart=$project-investigation
docker run -d --name "$restart" --network none --restart no \
  --mount "type=volume,source=$volume,target=/var/lib/clickhouse" \
  -e CLICKHOUSE_SKIP_USER_SETUP=1 clickhouse/clickhouse-server:25.8.15.35
for i in $(seq 1 30); do
  docker exec "$restart" clickhouse-client --query 'SELECT 1' && break
  sleep 1
done
[ "$(docker exec "$restart" clickhouse-client --query "SELECT uuid FROM system.tables WHERE database='causalatch' AND name='spans'")" = "$original" ]
[ "$(docker exec "$restart" clickhouse-client --query 'SELECT count() FROM causalatch.spans FINAL')" = 2 ]
docker stop "$restart"
docker rm -v "$restart"

mkdir -m 0700 "$root/interruptions"
sudo python3 -B deploy/test-checkpoint-interrupt.py "$bundle" "$root/catalog" "$root/interruptions" "$root/causalatch" \
  | tee "$evidence/interruption-accounting.txt"

variant() {
  sudo python3 - "$bundle" "$1" <<'PY'
import json, shutil, sys, uuid
from pathlib import Path
source = Path(sys.argv[1])
key = uuid.uuid4().hex
target = source.with_name(key)
shutil.copytree(source, target)
path = target / "manifest.json"
manifest = json.loads(path.read_bytes())
manifest["id"] = key
mode = sys.argv[2]
if mode == "stale":
    manifest["created_ns"] -= 1
elif mode == "uuid":
    manifest["binding"]["Spool"]["TableUUID"] = str(uuid.uuid4())
else:
    before = manifest["ddl"]
    manifest["ddl"] = before.replace("index_granularity = 2048", "index_granularity = 4096")
    assert manifest["ddl"] != before
path.write_text(json.dumps(manifest))
print(target)
PY
}
for mode in stale uuid schema; do
  changed=$(variant "$mode")
  "${checkpoint[@]}" publish --bundle "$changed" --catalog "$root/catalog"
  options=()
  if [ "$mode" != stale ]; then options=(--allow-stale); fi
  if "${checkpoint[@]}" restore "${options[@]}" --bundle "$changed" --catalog "$root/catalog" --binary "$root/causalatch" --root "$root/restored" > "$evidence/$mode.log" 2>&1; then
    echo "Restore accepted $mode checkpoint" >&2
    exit 1
  fi
  if [ "$mode" != stale ]; then
    operation=$(sed -n 's/^checkpoint restore operation \([0-9a-f]\{32\}\)$/\1/p' "$evidence/$mode.log")
    [[ $operation =~ ^[0-9a-f]{32}$ ]]
    "${checkpoint[@]}" cleanup --root "$root/restored" --id "$operation" --apply | tee -a "$evidence/rejected-restore-cleanup.txt"
  fi
done
grep -q 'stale checkpoint' "$evidence/stale.log"
grep -q 'restored bbolt checkpoints differ' "$evidence/uuid.log"
grep -Fq 'The table has a different definition' "$evidence/schema.log"
sudo test "$(sudo find "$root/restored" -name investigation.json | wc -l)" -eq 1
if "${checkpoint[@]}" activate; then
  echo 'Writable promotion unexpectedly succeeded' >&2
  exit 1
fi
sudo mv "$bundle/warehouse.zip" "$root/warehouse.saved"
if "${checkpoint[@]}" restore --allow-stale --bundle "$bundle" --catalog "$root/catalog" --binary "$root/causalatch" --root "$root/restored"; then
  echo 'Restore accepted missing component' >&2
  exit 1
fi
sudo mv "$root/warehouse.saved" "$bundle/warehouse.zip"
printf x | sudo tee -a "$bundle/warehouse.zip" >/dev/null
if "${checkpoint[@]}" restore --allow-stale --bundle "$bundle" --catalog "$root/catalog" --binary "$root/causalatch" --root "$root/restored"; then
  echo 'Restore accepted corrupt component' >&2
  exit 1
fi

# Only the disposable source fixture is opened to record the mismatch. The
# Compose writers remain stopped and the source warehouse stays disconnected.
sudo rm -- "$root/runtime.db.checkpoint-fence" "$root/spool/telemetry.db.checkpoint-fence"
sudo env "PATH=$PATH" CAUSALATCH_CHECKPOINT_MISMATCH_SOURCE="$root/spool/telemetry.db" \
  "$cp" test -count=1 -v ./internal/telemetry -run '^TestCheckpointMismatchFixture$'
"${checkpoint[@]}" backup --project "$project" --binary "$root/causalatch" \
  --runtime "$root/runtime.db" --spool "$root/spool/telemetry.db" --root "$root/archives" > "$evidence/mismatch-backup-path.txt"
mismatch_bundle=$(cat "$evidence/mismatch-backup-path.txt")
"${checkpoint[@]}" publish --bundle "$mismatch_bundle" --catalog "$root/catalog"
"${checkpoint[@]}" restore --bundle "$mismatch_bundle" --catalog "$root/catalog" \
  --binary "$root/causalatch" --root "$root/restored" > "$evidence/mismatch-restore-path.txt"
mismatch_target=$(cat "$evidence/mismatch-restore-path.txt")
sudo cat "$mismatch_target/investigation.json" > "$evidence/mismatch-investigation.json"
sudo cat "$mismatch_bundle/manifest.json" > "$evidence/mismatch-manifest.json"
sudo env "PATH=$PATH" CAUSALATCH_CHECKPOINT_MISMATCH_RESTORED="$mismatch_target/telemetry.db" \
  "$cp" test -count=1 -v ./internal/telemetry -run '^TestCheckpointRestoredMismatch$'

image=$(docker inspect -f '{{.Image}}' "$normalizer")
if timeout 20s docker run --rm --network none --read-only --user 0:0 \
  --mount "type=bind,source=$mismatch_target,target=/spool,readonly" \
  --mount "type=bind,source=$CAUSALATCH_DURABLE_PASSWORD_FILE,target=/run/secrets/writer,readonly" \
  -e CLICKHOUSE_URL=http://clickhouse:8123/ -e CLICKHOUSE_USER=spool_writer \
  -e CLICKHOUSE_PASSWORD_FILE=/run/secrets/writer -e CAUSALATCH_TELEMETRY_SPOOL=/spool/telemetry.db \
  "$image" > "$evidence/mismatch-normalizer.log" 2>&1; then
  echo 'Normalizer unexpectedly started with a staged mismatched spool' >&2
  exit 1
fi
grep -Fq 'store is fenced for checkpoint or investigation' "$evidence/mismatch-normalizer.log"

sudo python3 - "$evidence" "$mismatch_target" <<'PY'
import hashlib, json, sys
from pathlib import Path
evidence, target = map(Path, sys.argv[1:])
healthy = json.loads((evidence / "manifest.json").read_bytes())
captured = json.loads((evidence / "mismatch-manifest.json").read_bytes())
restored = json.loads((evidence / "mismatch-investigation.json").read_bytes())
assert captured["binding"]["Spool"] == dict(healthy["binding"]["Spool"], Mismatch=True)
assert restored["binding"] == captured["binding"]["Spool"]
assert restored["mode"] == "investigation-only"
assert captured["logical"] == healthy["logical"]
with (target / "telemetry.db").open("rb") as spool:
    assert hashlib.file_digest(spool, "sha256").hexdigest() == captured["files"]["telemetry.db"]["sha256"]
print(f'Mismatch preserved for {restored["binding"]["Endpoint"]} and {restored["binding"]["TableUUID"]}')
PY

# The source services remain stopped. Challenge the publication path using
# a separate disposable runtime file, keeping the original evidence untouched.
orphan_runtime="$root/orphan-runtime.db"
CAUSALATCH_CHECKPOINT_ORPHAN_RUNTIME="$orphan_runtime" go test -count=1 -v . -run '^TestCheckpointOrphanConflictFixture$'
sudo sha256sum "$orphan_runtime" "$root/spool/telemetry.db" > "$evidence/orphan-before.sha256"
sudo rm -- "$root/spool/telemetry.db.checkpoint-fence"
if "${checkpoint[@]}" backup --project "$project" --binary "$root/causalatch" \
  --runtime "$orphan_runtime" --spool "$root/spool/telemetry.db" --root "$root/archives" \
  > "$evidence/orphan-backup-output.txt" 2> "$evidence/orphan-backup.log"; then
  echo 'Backup accepted orphan conflict metadata' >&2
  exit 1
fi
grep -Fq 'checkpoint conflict without a records bucket' "$evidence/orphan-backup.log"
grep -Fq 'bbolt checkpoint helper failed (exit status 1)' "$evidence/orphan-backup.log"
if grep -Fq 'Expecting value:' "$evidence/orphan-backup.log"; then
  echo 'Helper failure was reported as a JSON parsing error' >&2
  exit 1
fi
test ! -s "$evidence/orphan-backup-output.txt"
orphan_operation=$(sed -n 's/^checkpoint backup operation \([0-9a-f]\{32\}\)$/\1/p' "$evidence/orphan-backup.log")
[[ $orphan_operation =~ ^[0-9a-f]{32}$ ]]
sudo test ! -e "$root/archives/$orphan_operation"
sudo test ! -e "$root/catalog/$orphan_operation.json"
sudo test -d "$root/archives/.checkpoint-operation-$orphan_operation/stage"
test -z "$(sudo ls -A "$root/archives/.checkpoint-operation-$orphan_operation/stage")"
sudo sha256sum -c "$evidence/orphan-before.sha256" | tee "$evidence/orphan-integrity.txt"
"${checkpoint[@]}" cleanup --root "$root/archives" --id "$orphan_operation" --apply | tee "$evidence/orphan-cleanup.txt"

sudo python3 -B - "$root" <<'PY' | tee "$evidence/final-resource-accounting.txt"
import json, sys
from pathlib import Path
sys.path.insert(0, "deploy")
import checkpoint_resources as resources
root = Path(sys.argv[1])
counts = {"containers": 0, "scratch_volumes": 0, "staging_directories": 0, "unpublished_warehouse_volumes": 0}
for name in ("archives", "restored", "interruptions"):
    for owner in (root / name).glob(resources.OWNER_PREFIX + "*"):
        token = owner.name.removeprefix(resources.OWNER_PREFIX)
        with resources.existing_operation(root / name, token) as op:
            counts["containers"] += len(resources.get("docker", "container", "ls", "--all", "--quiet", "--filter",
                                                     "label=causalatch.checkpoint.id=" + token).splitlines())
            counts["scratch_volumes"] += resources.volume_info(op.scratch) is not None
            counts["staging_directories"] += op.stage.exists()
            if op.warehouse and not op.final.exists():
                counts["unpublished_warehouse_volumes"] += resources.volume_info(op.warehouse) is not None
assert not any(counts.values()), counts
print(json.dumps(counts, sort_keys=True))
PY
