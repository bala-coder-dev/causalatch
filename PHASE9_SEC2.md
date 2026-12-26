# SEC-2 investigation warehouse access

The packaged durable console already authenticated to ClickHouse as `spool_reader`. Its SELECT grant covered the entire spans table, including columns replay does not read. The packaged demo console used `default`. The authenticated server accepted an explicitly configured warehouse identity without restricting it to the read-only account.

| Path | Before | After |
| --- | --- | --- |
| Authenticated demo console | ClickHouse `default` | `spool_reader`, with the same column grant as the durable console |
| Authenticated durable console | `spool_reader`, SELECT on the full spans table | `spool_reader`, SELECT on ten replay columns only |
| Durable normalizer | `spool_writer`, with the existing grants and storage network | Existing writer with the same grants and network |
| Reconciliation | Existing operator access to authoritative bbolt | Existing operator access to authoritative bbolt |

The reader grant is `SELECT(trace_id, span_id, parent_span_id, run_id, record_id, operation_name, status_code, start_ns, end_ns, links) ON causalatch.spans`. It covers lookup by run or trace and the existing `FINAL` query. The role receives no explicit privileges on unrelated tables, raw span attributes, writes, schema operations or administration. ClickHouse can still expose implicit system metadata such as `currentUser()`.

The authenticated console requires the exact reader account and a password file whenever a warehouse endpoint is configured. The secret stays in the backend. The durable console still uses the internal storage network and reads bbolt through a read-only mount. If a configured reader cannot authenticate or reach ClickHouse, investigation can still return authoritative runtime evidence with telemetry marked unavailable and no ETag. An absent or empty configured secret prevents console startup. Deliberately omitting the warehouse endpoint allows runtime-only operation.

For a disposable Linux demo, generate fixtures in a private path and export the two console inputs before starting Compose. Run the console with UID and GID matching the operator who owns the secret. The script creates test fixtures. Use an independently provisioned, access-controlled secret and a matching ClickHouse user configuration for an operational installation.

```sh
dir=$(mktemp -d)
CAUSALATCH_DURABLE_FIXTURES="$dir" sh deploy/test-durable-compose.sh configure
export CAUSALATCH_CONSOLE_READER_USERS_FILE="$dir/console-reader.xml"
export CAUSALATCH_DURABLE_READER_FILE="$dir/reader"
export CAUSALATCH_CONSOLE_UID=$(id -u)
export CAUSALATCH_CONSOLE_GID=$(id -g)
```

To rotate the reader password, update the ClickHouse account and the mounted secret, then restart the console to load the replacement. During rotation, invalid or revoked credentials produce unavailable telemetry, even if a request presents a previously valid ETag. No request retries with another identity.

The durable Compose regression runs the packaged console against pinned ClickHouse. It checks the actual account and grants, rejects unrelated reads and write and administrative operations, tests missing, invalid and revoked credentials, and verifies that an outage-buffered span appears after ClickHouse returns. Existing operator authentication remains in place. The audit's separate finding on shared operator credentials and global login throttling remains outside this change.
