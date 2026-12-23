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
cleanup() {
  "${compose[@]}" logs --no-color > "$evidence/source.log" 2>&1 || true
  "${compose[@]}" down --volumes || true
  if [ -n "$target" ] && sudo test -f "$target/investigation.json"; then
    volume=$(sudo python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["warehouse_volume"])' "$target/investigation.json")
    [[ $volume =~ ^causalatch-investigation-[0-9a-f]{32}$ ]] && docker volume rm "$volume" || true
  fi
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
for service in collector normalizer clickhouse; do
  [ "$(docker inspect -f '{{.State.Running}} {{.HostConfig.RestartPolicy.Name}}' "$project-$service-1")" = "false no" ]
done
[ "$(docker inspect -f '{{len .NetworkSettings.Networks}}' "$db")" = "0" ]
if "${checkpoint[@]}" restore --bundle "$bundle" --catalog "$root/catalog" --binary "$root/causalatch" --root "$root/restored"; then
  echo 'Unpublished checkpoint was accepted' >&2
  exit 1
fi
sudo mkdir -m 0700 "$root/archives/.interrupted"
if "${checkpoint[@]}" publish --bundle "$root/archives/.interrupted" --catalog "$root/catalog"; then
  echo 'Interrupted capture was published' >&2
  exit 1
fi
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
assert restored["binding"]["OutstandingSpans"] == 2
assert restored["binding"]["Identities"] == 3
assert manifest["logical"]["rows"] == 2
assert restored["mode"] == "investigation-only"
assert (target / "telemetry.db.checkpoint-fence").is_file()
print(f"UUID preserved: {sys.argv[3]}; 2 logical rows, 3 identities, 2 outstanding spans")
PY
sudo env "PATH=$PATH" CAUSALATCH_RESTORED_RUNTIME="$target/runtime.db" \
  "$cp" test -count=1 -v . -run '^TestCheckpointRestoredRuntime$'
if "${checkpoint[@]}" activate; then
  echo 'Writable promotion unexpectedly succeeded' >&2
  exit 1
fi
sudo mv "$bundle/warehouse.zip" "$root/warehouse.saved"
if "${checkpoint[@]}" restore --bundle "$bundle" --catalog "$root/catalog" --binary "$root/causalatch" --root "$root/restored"; then
  echo 'Restore accepted missing component' >&2
  exit 1
fi
sudo mv "$root/warehouse.saved" "$bundle/warehouse.zip"
printf x | sudo tee -a "$bundle/warehouse.zip" >/dev/null
if "${checkpoint[@]}" restore --bundle "$bundle" --catalog "$root/catalog" --binary "$root/causalatch" --root "$root/restored"; then
  echo 'Restore accepted corrupt component' >&2
  exit 1
fi
