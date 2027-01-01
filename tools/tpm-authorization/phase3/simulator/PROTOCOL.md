# Phase 3 Milestone 2R local simulator

This prototype uses the approved M1 signed proposal format unchanged. Its branch descends from the isolated M2 commit to retain all 60 regressions. The simulator has no execution path, AWS adapter, KMS integration, or TPM NV operation.

## Services and trust

| Service | Local interface | Authority |
| --- | --- | --- |
| Primary vault | `observe`, `append`, `settle` | The journal peer may append and settle. The journal, custody, and broker peers may obtain nonce-bound observations. A successful create of an event slot spends the operation and nonces. |
| Custody vault | `observe`, `sync` | On authenticated journal request, custody independently reads primary over pinned TLS, verifies the signed history, and appends only the finalized suffix. It accepts no event bytes from the caller. |
| Witness journal | `submit`, `recover`, `confirmed` | The authenticated requester may submit its bound proof or request recovery. Only the broker peer may check local confirmation. SQLite is a rebuildable projection and retains unresolved attempts. |
| Witness broker | `prepare`, `receipt`, `verify` | The authenticated requester submits signed proposal evidence and retrieves or verifies only its receipt. The broker constructs canonical assertions from verified records and signs with its enrolled fixture key. |

Each service listens on `127.0.0.1` only. TLS 1.3 requires client certificates, and each side verifies an enrolled peer fingerprint. Server identity is pinned in addition to CA validation. The server derives the principal from the certificate. It ignores caller-supplied identity headers. `Trust` copies and freezes the pinned public role keys and policy catalog. The trust digest binds the catalog and all three simulator key IDs and SPKI fingerprints. Signatures use ECDSA P-256 with SHA-256, canonical JSON and distinct `CausaLatch/Phase3/2r/<kind>/v1` domains. The M1 client signature uses the existing TPM/CNG test key. The simulator has explicit test-only signer callbacks for the primary, custody and broker roles. It does not use them as a fallback for the client key.

The test runner creates ephemeral TLS certificates in disposable directories and passes synthetic role key scalars only in memory to Windows crash workers. It does not export TPM key material. The local services run within one simulator process with separate TLS identities and databases. These fixtures do not establish separate OS users, administrative independence, hardware-backed broker keys, or cloud storage guarantees.

## Object and database schemas

Each vault has a separate SQLite file with a pinned `metadata(identity)` and `objects(name, value)` table. Object names are primary keys. An existing name may only be observed or retried with identical canonical bytes. `event/<16-digit hex sequence>` holds the signed primary event. `decision/<sequence>` holds the signed disposition. An event contains the broker-signed preparation, signed M1 proposal bundle, and primary pre-write time interval. A decision binds the complete signed event hash, disposition and trusted-clock fixture observation. Custody stores the exact event and decision, then signs its own nonce-bound observation. Observation responses carry the complete bounded history so both peers can independently verify it.

The journal database has `metadata(identity)` and one `projection(id=1, history, pending)` row. `history` is a canonical prefix verified against both vaults. `pending` is null or a canonical `{phase, prepare}` object. A valid but older projection is rebuilt from verified history. A projection that diverges cannot be replaced by a normal recovery call. The broker store uses create-only `prepare/<attempt>` and `receipt/<attempt>` objects. The attempt digest binds the exact signed M1 proposal and authenticated requester. A retry retrieves the original proof or receipt bytes. The receipt binds the trust, journal, epoch, sequence, predecessor, event, disposition, operation, attempt, requester, policy, proposal, and verification times. It always sets `execution_allowed=false`.

Every open requires the expected schema, storage identity and SQLite integrity check. Storage uses DELETE rollback journaling and `synchronous=EXTRA`. Writable transactions use `BEGIN IMMEDIATE`. The simulator caps vaults at 16 events, broker preparations at 64, and RPC messages at 2 MiB. Independent replay checks the sequence, previous event and disposition hashes, immutable trust, role signatures, operation identity and nonce uniqueness. No projection, broker cache, or exported receipt is authoritative by itself.

## Crash and expiry behavior

| State or interruption | Recovery |
| --- | --- |
| `PREPARED` saved and no send attempted | The same proof can proceed while current. Once definitely expired it returns `REJECTED_NOT_SENT` and clears the unsent preparation. |
| `IN_FLIGHT` saved but no primary event observable | Retry only the exact proof while eligible. After expiry, remain in `HOLD` because absence after an ambiguous send is insufficient evidence that it never committed. |
| Primary event created, decision missing | The attempt is spent. Reopen and settle against the stored event and current clock interval. An observation outside the provable expiry window becomes `SPENT_UNCONFIRMED` and cannot receive a positive receipt. |
| Primary finalized, custody missing or unavailable | No receipt. Retry custody replication from authenticated primary history. A divergent custody prefix blocks instead of being overwritten. |
| Both vaults confirm, projection is old or finalization interrupted | Verify both histories, then replace only a matching older projection. No second primary object is created. |
| Receipt stored but delivery lost | Revalidate current anchor evidence and return the original canonical signed bytes. The operation remains spent. |

Varying windows or process timing is not benchmark execution. The tests inject time explicitly. Simulator process exits are not machine power cuts. SQLite object stores and synthetic signer roles establish protocol behavior under the test model, not production rollback resistance. Restoring the independent vaults together, replacing their trusted signer processes, or compromising the shared OS account is outside the demonstrated boundary. Actual S3 Object Lock, KMS, independent administrator credentials, and OS file and key permissions require separately approved qualification.

## Reproduce on Windows

Use the existing Phase 2 Python environment and provisioned current-user client TPM key. No cloud credentials are needed. The test harness creates fresh, disposable simulator directories, TLS fixtures and independent vault files.

```powershell
python -B -m unittest discover -s tools/tpm-authorization -p 'test_simulator_2r.py' -v
python -B -m unittest discover -s tools/tpm-authorization -v
```
