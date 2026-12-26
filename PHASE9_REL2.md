# Phase 9 REL-2 · Checkpoint interruption cleanup

The comparison baseline is `b097150311ec9d745444adbfeee1a8e37487a087`, whose runtime is unchanged by report commit `dbcfff48ebf45791bec2420b64723922a9fe8d0f`.

## Baseline reproduction

The baseline used native `try/finally` cleanup only after ClickHouse startup completed. It created the warehouse volume before entering that block. Failure still left private staged evidence, and termination bypassed the block entirely. The local reproduction ran the real baseline restore staging code against a disposable Docker-command simulator because the local Docker daemon was unavailable. Counts are after the failing process exited. Each staging directory held six files, including both bbolt stores and the archive.

| Failure boundary | Staging directories | Simulated warehouse volumes | Simulated warehouse containers |
| --- | ---: | ---: | ---: |
| ClickHouse readiness failure | 1 | 1 | 1 |
| Native restore rejection | 1 | 1 | 0 |
| Termination after volume allocation | 1 | 1 | 0 |
| Termination after container creation | 1 | 1 | 1 |

## Ownership and safeguards

Before touching the source or staging evidence, the operator tool reserves a random 32-hex ID in the private root. It holds a Linux advisory lock on the ownership record, syncs the record and directory, and uses ID-derived resource names with exact ID, operation and resource labels. Docker command subprocesses inherit this lock so cleanup waits for an in-flight client if the operator process disappears. Published results are atomically renamed from private staging. The cleanup command refuses an active operation or any existing published result, including one whose completion marker needs investigation. It checks labels, isolation and mounts on its temporary worker, and checks named volumes for foreign attachments, including stopped containers. It uses the inspected container ID and removes volumes without force.

The version 2 journal explicitly stores the operation ID and type, immutable image ID, expected worker and scratch names, the expected investigation volume for a restore, and the inspected source volume identity for a backup. The borrowed identity includes the Docker name, driver, scope, mountpoint and creation time. Cleanup revalidates the complete label set and the complete resolved mount topology, with the pinned worker command, environment, isolation and resource configuration. A changed or ambiguous resource fails inspection before reclamation. An older or corrupted journal requires separate operator review.

The command previews by default. `--apply` deletes only the named operation's staging and owned temporary Docker resources, leaving its ownership record for interruption recovery and repeated cleanup. Staging cleanup accepts only the flat set of checkpoint artifact filenames and refuses a held advisory file lock, a mounted stage, symbolic links, hard links, and unrelated entries. The ownership record contains the random identifier and operation type. It contains no incident evidence. Capture cleanup preserves the original warehouse volume and never clears source fences or modifies the catalog. A successful restore keeps its warehouse volume and investigation files. There is no writable promotion or automatic pruning.

Run these commands on the trusted local Linux Docker host. Do not manually take over unfinished investigation resources while cleanup is running. A Docker daemon error or an unrecognized resource blocks cleanup. Previously interrupted operations without an ownership record require manual inventory. Reclamation uses normal filesystem unlink and Docker volume removal. Encrypted storage and the operating environment's media-retirement controls remain necessary for sensitive evidence.

## Qualification

The real Compose interruption matrix kills restore workers after stage allocation, first component copy, bbolt validation, each volume allocation, container startup, ClickHouse readiness, database and schema creation, archive copy, native restore, logical validation, shutdown, and before or after atomic publication. It interrupts cleanup after container removal and reruns it. Additional cases cover protected active ownership, foreign volume attachments, wrong labels, and preservation of a borrowed capture source volume. The Linux guest test separately power-cuts an ext4 journal during staging and again at the synced deletion boundary. It boots the same disk and replays cleanup. Docker volume and container behavior is exercised by the real Compose matrix.

The first checkpoint CI run passed the Compose matrix, but its Linux guest wrapper did not reliably detect the second receipt and the shell pipeline masked the resulting timeout. The corrected wrapper normalizes the serial stream, propagates failures through `tee`, and requires the final post-reboot receipt. A green status from the earlier wrapper is insufficient evidence for the guest qualification.
