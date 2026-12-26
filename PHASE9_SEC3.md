# SEC-3 operator authentication

The prior console used one shared environment password, one SHA-256 digest and a process-local throttle and session map. The Linux deployment now uses an isolated authority process and a dedicated bbolt database. All console replicas consult that authority before their investigation handler, including conditional requests. The authority has no incident, spool or ClickHouse access. SEC-2 warehouse grants are independent of operator access.

## Provision and operate

Use a trusted single Linux Docker host with a current kernel supporting openat2. Keep the private directories on an encrypted filesystem that honors file and directory sync. Choose absolute, real paths under trusted parents. Configure a protected anchor directory on storage independent of ordinary authentication database snapshot and restore operations.

```sh
export CAUSALATCH_AUTH_ROOT=/srv/causalatch/operator-auth
export CAUSALATCH_AUTH_ANCHOR_DIR=/srv/causalatch-trust/operator-auth
sudo install -d -o 65531 -g 65531 -m 0700 \
  "$CAUSALATCH_AUTH_ROOT/state" "$CAUSALATCH_AUTH_ROOT/admin" "$CAUSALATCH_AUTH_ANCHOR_DIR"
sudo install -d -o 65531 -g 65530 -m 0750 "$CAUSALATCH_AUTH_ROOT/public"

# Also configure the SEC-2 ClickHouse credentials and durable runtime mount.
docker compose -f compose.durable.yaml -f compose.console.durable.yaml \
  run --build --rm --no-deps auth operator-auth init
docker compose -f compose.durable.yaml -f compose.console.durable.yaml up -d --build
```

A host administrator provisions an individual operator using a protected standard input. Disable shell tracing and use a password manager or a no-echo terminal prompt feeding standard input. Never put passwords in command arguments or Compose environment settings.

```sh
docker compose -f compose.durable.yaml -f compose.console.durable.yaml \
  exec -T -u 0 auth /causalatch operator-auth create -name alice < /protected/secret-input
```

Use the same command with `rotate`, `disable`, or `revoke`. Rotate requires protected standard input. Disable and revoke require no password input. Sessions are invalidated by an account revision change. The operator role grants read-only investigation access. Administrative authorization is the kernel-verified root principal on a separate socket. Use host access auditing for individual administrator attribution.

The console has no direct access to authentication state or administration. Its account calls use pathname sockets with kernel peer UID checks on both sides. The authority uses UID 65531, and the console process must use its configured non-root UID. Group 65530 gives console traversal and socket connection access only. Keep the default loopback port mapping for local use. A shared deployment requires a TLS ingress, a fixed trusted ingress address in `CAUSALATCH_CONSOLE_PROXY_IP`, replacement of incoming X-Forwarded-For with the transport client address at ingress, and prevention of direct backend access. NAT and IPv6 prefix grouping can combine clients into one source budget.

## Anchor durability and recovery

Account changes publish a checksummed pending generation to the independent anchor, commit the credential roster and audit in bbolt, then durably settle the anchor. Each file publication writes a private temporary file, syncs and closes it, renames within the same directory, and syncs the directory. An advisory lock on a stable file in the trust directory prevents a second live authority from publishing to the same anchor. A pending anchor finalizes on restart only when the synced database matches its exact target roster. A mismatch or incomplete write leaves authorization closed.

Take an auth-only database copy while the authority is stopped and fenced against service restart. Retain permissions and do not modify the evidence checkpoint format. Archive the current anchor separately under restricted, encrypted, versioned storage. Retain an independently protected record of the latest generation and anchor checksum. A backup copy alone cannot attest that no later revocation occurred. Recover a lost anchor only using an independently verified current anchor and trusted latest-generation record. If freshness or provenance is uncertain, keep the old deployment closed. Isolate its state and explicitly initialize and provision a fresh deployment from the independently verified active operator roster with fresh passwords. Backing up and rolling back the database and anchor together is outside the security model.

An auth-only restore should be staged with the authority stopped. Preserve the current trusted anchor, compare the restored database to it on activation, and keep the previous database isolated for investigation. Missing, corrupt and stale credential state fails closed. Each authority startup drops previous sessions and holds login for five measured minutes. Replica-only restarts preserve sessions. The authority does not count downtime or wall-clock jumps toward the hold. The bbolt throttle transaction stores both a reservation and its logical high-water value. No Go monotonic timestamp is serialized.

## Qualification

Run the two workflows on the candidate SHA. The durable Compose job starts two real console replicas and verifies shared authorization, revocation, request budgets and restart behavior. The Linux guest reuses the Phase 9 abrupt QEMU power-off harness and reboots ext4 images at anchor file-sync, rename, directory-sync, and post-database-commit boundaries. Those tests exercise Linux filesystem ordering with a virtual disk and host cache bypass. They do not validate a production controller's cache or power-loss behavior.

Use the workload artifact for all 18 paired executions. Replica job logs retain sampled session and login latency. The authority is a single availability dependency, password-only access remains susceptible to phishing, and a distributed source flood can consume the finite deployment verification budget. Recovery is operator-controlled.
