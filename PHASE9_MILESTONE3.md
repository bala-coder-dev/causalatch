# Phase 9 Milestone 3 · Production checkpoint recovery

The baseline is `2a1148d233406487c59537c34555c44cf047c994`. The workflow supports full checkpoints for one Linux Docker host, the durable Compose topology, and locally accessible runtime and spool files. Restored environments support investigation. The activation command returns an error because this workflow has no authority that can prove exclusive ownership of the original writer and every producer across hosts.

## Capture and publication

Build the operator binary with `go build -o causalatch .`. Quiesce scheduled runtime jobs and producers using the deployment's normal controls. Supply the runtime file from the deployment inventory and the host path of the normalizer's mounted spool. The process needs host Docker control and filesystem access to the two stores. The source warehouse volume must be attached only to the named source container.

```sh
python3 deploy/checkpoint.py backup --project causalatch-durable \
  --binary ./causalatch --runtime /evidence/causalatch.db \
  --spool /source-spool/telemetry.db --root /protected/checkpoints
```

Capture installs persistent fences adjacent to both bbolt files. Runtime creation and simulation, writable reconciliation, and durable normalizer startup check that fence before and after they acquire their file lock. The operator command disables container restart policies, stops Collector before the normalizer, stops the original warehouse, and disconnects its networks. The isolated backup container uses the original named volume and no Docker network or published port. Access to the privileged local Docker socket is the administrative trust boundary. Stop other writers, service supervisors outside Docker, and direct volume access before capture. Keep the fencing controls in place if backup is interrupted.

The file helper waits on the runtime lifecycle lock for an admitted simulation, including its telemetry flush, or a reconciliation write to finish. It then opens bbolt read-only and holds both database locks through ClickHouse capture. Native `Tx.WriteTo` produces the file snapshots. Native ClickHouse `BACKUP TABLE` produces the warehouse archive. The tool checks the deterministic `FINAL` row stream on both sides of capture using a bounded buffer and preserves pending and quarantine state byte-for-byte at the record level. An accepted INSERT may therefore coexist with its still-pending batch. The runtime lifecycle lock is local coordination state and is not included in a checkpoint.

Use private directories on encrypted storage. A separately authorized publisher should have write access to the catalog while the capture principal should have read access at most. The catalog must be outside the backup tree and protected from changes by principals who can replace archive files. Keep catalog and bundle copies under independent retention controls. The workflow supplies hashes and atomic catalog entry creation. The operating environment supplies encryption, access control, and protection against rollback of the trusted catalog itself.

```sh
python3 deploy/checkpoint.py publish --bundle /protected/checkpoints/<id> --catalog /trusted/checkpoint-catalog
```

The capture uses a private staging directory and a random checkpoint ID. Artifact files, manifest, completion marker, and their directories are synced before the bundle is eligible for publication. The catalog pins the manifest file's SHA-256 and byte size using a new entry. Restore requires both a sealed bundle and its matching catalog entry. Keep the published checkpoint immutable. A partially copied or altered bundle fails validation before restore.

Before resuming **the original source**, check that capture containers are gone and retain its original runtime, spool, and ClickHouse volume. Restore the source Docker network configuration using the known Compose project, then remove only that capture's two fence markers and restart producers through the deployment's usual controls. If a capture failed, inspect the retained artifacts and original stores before releasing the fence. This resumes the original deployment; it does not promote a restored checkpoint.

## Isolated restore

```sh
python3 deploy/checkpoint.py restore --binary ./causalatch \
  --bundle /protected/checkpoints/<id> --catalog /trusted/checkpoint-catalog \
  --root /protected/investigations
```

Restore checks the catalog and all component hashes, then stages fenced files under a fresh investigation directory. It opens bbolt strictly read-only, checks database structure and runtime storage keys, and validates the original spool marker, identity ledger, and queue accounting. It never calls the initializing runtime opener. It restores the ClickHouse archive into a precreated, empty table in a fresh isolated volume. The database comparison includes the original table UUID, canonical DDL, and streamed logical rows. It stops the isolated container before publishing `investigation.json`. Treat directories without that file as incomplete. Review or discard them using their unique investigation IDs.

Capture and restore now print an operation ID before allocating evidence or Docker resources. Each ID has a synced ownership record in the private root. Working files stay in that operation's private staging directory until the validated result is published by rename. For an interrupted operation, inspect the reclaim plan before applying it.

```sh
python3 deploy/checkpoint.py cleanup --root /protected/investigations --id <operation-id>
python3 deploy/checkpoint.py cleanup --root /protected/investigations --id <operation-id> --apply
```

Use the capture root for an interrupted backup and the investigation root for an interrupted restore. The cleanup command checks the operation lock, labels, Docker attachments, and whether the result was published. It retains a small ownership record so repeated cleanup is safe. Completed investigations and checkpoint bundles have a separate retention policy. Capture cleanup leaves source fences in place and preserves the borrowed source volume. Operations created by older software have no ownership record and require manual review. See [REL-2 qualification and limits](PHASE9_REL2.md).

A structurally valid spool with a persisted destination mismatch can be captured if the configured endpoint and the source table UUID still match its original binding. The checkpoint and restored spool retain the mismatch flag and binding. Investigation leaves the normalizer and delivery disabled. If the original table is unavailable or has been replaced, full checkpoint capture still fails.

A newer checkpoint in the catalog makes an older bundle stale by default. `--allow-stale` permits investigation of an older checkpoint. Every restore stays fenced. For runtime-only investigation, use the existing authenticated/read-only investigation configuration pointed at the staged runtime file. Use a local isolated ClickHouse reader for the restored warehouse volume. Do not attach a producer or normalizer to the investigation volume.

| Compatibility input | Required match |
| --- | --- |
| Original endpoint | Source normalizer configuration equals the exact endpoint from the spool binding. Restore preserves that binding byte-for-byte. |
| Table UUID | Source, precreated target, and restored target retain the UUID from the spool. |
| Schema | Source uses the supported versionless `ReplacingMergeTree` layout. Restored DDL and native archive definition must match. |
| ClickHouse release and image | Exact release `25.8.15.35` and the captured Docker image ID. |
| Normalizer | The source normalizer Docker image ID must be available for compatibility validation. Restore does not start it. |
| bbolt spool and runtime | Existing file formats, initialization marker, transaction identities, and storage binding must validate. The persisted mismatch flag must match the restored spool. |

## Verification

The Compose fixture includes two incident runs, one verified and one committed with verification absent. It includes three admitted telemetry identities and two outstanding spans, one of which already exists in ClickHouse. It checks the original UUID, the preserved overlap, exact and conflicting retries against a disposable spool copy, and replay outcomes. CI collects backup and restore wall time, operator process peak RSS, component sizes, and Compose diagnostics. Operator RSS excludes the separate ClickHouse server process.

The fixture also captures and restores a second checkpoint after recording a real mismatch on the disposable source spool. It compares the restored spool hash and destination binding, checks that the normalizer rejects the staged fence, and checks that the persisted mismatch alone blocks admission on a writable test copy.

Crash-consistent recovery preserves the data that each store can recover after a crash. Separate crash-consistent files can describe different instants. This workflow takes database-supported snapshots under a common writer fence. It preserves genuine incomplete incident evidence from before the checkpoint, and recovery makes no claims about writes after that checkpoint.
