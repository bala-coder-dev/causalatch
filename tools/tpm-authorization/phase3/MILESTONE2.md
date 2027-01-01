# Milestone 2 — Local Witness journal

Approved base `5ab7010961f057f57266f1414af09ee0e9a7b928`. This milestone implements a SQLite Witness journal for synthetic authorization. The Authority module remains a validator and has no journal write path. `WitnessJournal` is a local component in the review process. Separate service credentials, filesystem permissions, and independent administration have not been demonstrated.

## Schema and transaction protocol

`phase3/journal.py` defines the exact SQL schema. The database uses SQLite `STRICT` tables, an application ID, a 4096-byte page size, DELETE rollback journaling, and `synchronous=EXTRA`. The prototype limits journals to 1,024 events and 96 MiB of SQLite pages, with the original 64 KiB limit on each canonical entry. It audits the entire journal on every read and write transaction. This is suitable for the prototype's small history and was not benchmarked. [SQLite atomic commit and filesystem assumptions](https://sqlite.org/atomiccommit.html) · [SQLite synchronous modes](https://sqlite.org/pragma.html#pragma_synchronous)

| Table | Required storage and constraints |
| --- | --- |
| `journal_head` | Exactly one row with `singleton=1`, immutable policy catalog hash, current sequence, and current entry hash. Genesis is domain-separated and derived from the pinned catalog. |
| `journal_events` | Primary sequence, predecessor, unique event hash, unique operation ID, unique challenge nonce, unique manifest nonce, unique proposal digest, and canonical full entry bytes. |

For this milestone the Witness provisions an immutable catalog of approved targets for one journal, epoch, and pair of service identities. The catalog permits distinct operations in one journal without opening policy mutation or rotation. An entry retains the complete Authority-signed proposal and its nested client, challenge, and operator evidence, plus the Witness's verification context. The entry and proposal digests use distinct `journal-entry` and `proposal-envelope` domains. Verification metadata records the admitted policy hash, Witness ID, authenticated Authority and requester identifiers, and the time interval used for validation.

`consume()` takes `BEGIN IMMEDIATE`, validates the schema and full history, and obtains the current head and replay state. It independently verifies the signed proposal against these values and against the Witness's configured clock. It inserts one event and conditionally advances the head from the exact predecessor in the same transaction. It checks time again after both writes and before commit. This is a transaction-local deadline check and does not assert a trusted timestamp for the disk flush itself. The returned receipt is constructed after commit and close. An expired interval or time regression before commit rolls back both writes.

SQLite serialization gives one winner for contending proposals for the same predecessor. Two distinct operations submitted for that predecessor still require a fresh signed proposal for the next head. An exact retry after a successful append is rejected by `consume()`. The caller can separately use `lookup(proposal_digest)` to recover the existing receipt without causing a new consumption.

## Receipt and recovery contract

The receipt contains `version`, `journal_id`, `epoch`, `operation_id`, `sequence`, `previous_hash`, `event_hash`, `proposal_digest`, `status`, `execution_allowed`, and `verification`. `verify_receipt()` requires an exact match to canonical receipt bytes reconstructed from the intact journal. A receipt has no offline bearer value and `execution_allowed` is always false. There is no detached Witness signature or separately anchored joint commit in this implementation. A trusted journal read is required. No Witness private key is provisioned, and no software signing path was added.

`recover()` opens only an existing database. SQLite may first recover its rollback journal. The Witness checks SQLite integrity, expected schema and catalog, contiguous sequencing, predecessor hashes, signed evidence, indexed metadata, replay uniqueness, and the exact reconstructed head. Missing, malformed, corrupt, or inconsistent state fails closed without application-level repair or reinitialization. Preserve the database and any rollback journal on failure.

| Injected child exit | Reopened state and action |
| --- | --- |
| Before the transaction, during the write transaction, or immediately before `COMMIT` | Genesis remains current and lookup finds no receipt. The exact proposal can be validated again if it is still current and eligible. |
| Immediately after `COMMIT` or before receipt delivery | Entry and head are both present. Lookup recovers the one receipt, and resubmission fails. |
| During verification on reopening | A subsequent clean reopen recovers the already committed entry. Reopening does not re-execute anything. |

Any ambiguous outcome goes through lookup or recovery before another submission. No execution, dispatch, or automatic retry path exists. Windows subprocess exit testing is separate from machine power-loss qualification.

## Independent rollback anchor — NOT ESTABLISHED

| Candidate | Assessment |
| --- | --- |
| TPM NV counter | Could independently detect a decreasing generation if its lifecycle and authorization are protected. A counter alone does not bind the exact journal content. The previous Windows read-only probe established command advertisement, not permission to provision or update a counter. No NV writes or destructive experiments were run. [Microsoft TPM command blocking](https://learn.microsoft.com/en-us/windows/win32/tbs/command-blocking) |
| Independently administered Witness storage | Isolation would prevent the Authority or workstation from restoring the Witness directly. It does not prevent a privileged Witness restore from reverting both history and head. This local prototype shares a host and filesystem trust boundary. |
| External append-only journal or checkpoint | The recommended next storage boundary is a separately administered, linearizable append service retaining full event history and a live head. A signed checkpoint stored with the same database can be rolled back alongside it. Independently authenticated freshness, continuity, and recovery of the complete suffix are required. [Append-only consistency proofs](https://www.rfc-editor.org/rfc/rfc9162.html) |

The restoration test replays a prior unexpired authorization after replacing this disposable journal with an intact older image. This is an observed limitation. Hash chaining and SQLite integrity checks catch damaged and inconsistent state under the local trust assumptions. They cannot distinguish a complete older image or an adversarially reconstructed valid history from the current one without an independent anchor. Do not deploy this component as a production launch control.

## Threat model and test evidence

- **Caller or compromised Authority:** An Authority signature cannot replace the enrolled client signature, independent operator approval, or Witness's own policy validation. Caller IDs and clock values still come from a trusted local harness. Separate authenticated channels and storage isolation are deployment requirements, not claims of this test.
- **Journal writer or administrator:** SQLite transactions serialize concurrent calls, but a filesystem administrator can replace the database, manipulate the environment, or change the trusted clock. Hashes inside the same database provide no independent freshness. The implementation never opens or modifies TPM NV state and provides no hardware attestation.
- **Forged or stolen receipt:** Exact reconstruction from the live journal is required. A copy cannot trigger execution, and a fabricated result cannot pass journal verification without matching a committed entry.
- **Corruption and interrupted process:** Tests cover signed history modification, altered indexed fields, deleted and reordered records, sequence gaps, bad predecessors and heads, truncation, duplicate identities, corrupted database bytes, and a mismatched policy catalog. The crash harness terminates real child processes at all six named boundaries and verifies the receipt lookup after reopening.
- **Concurrent submissions:** A four-way exact-duplicate race produced one new receipt. Distinct proposals against one predecessor produced one winner, then the losing operation was freshly proposed and consumed at the next sequence. Fresh-predecessor tests separately reject both reused nonce types and duplicate operation identity.

The complete Windows suite passed **60 tests with zero skips** using the provisioned TPM/CNG test key. All 48 M1 tests were retained, including the 30 Phase 2 tests. There are 12 new tests covering immutable policy and the journal. Reproduce from the repository root with `python -B -m unittest discover -s tools/tpm-authorization -v` using the existing Phase 2 environment. The raw Windows log and JSON concurrency, crash, and receipt evidence accompany the review diff.
