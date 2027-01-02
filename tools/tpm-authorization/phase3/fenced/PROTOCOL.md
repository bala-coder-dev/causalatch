# Phase 3 Milestone 2S — Custody-fenced local simulator

This design implements the two High corrections from the review of `43df7aaa8a65e1f5660c398b05feae237786a632`. The primary can write a spend only with a one-shot custody grant for a previously reserved event. Only custody can attest that it observed the exact committed event in time. The broker issues a signed consumption receipt only after custody confirmation and Witness projection confirmation. Every report has `execution_allowed=false`.

## Compatibility and trust boundaries

M1 proposal formats, M2, and the reviewed 2R simulator are unchanged. Their existing tests remain part of the Windows suite. The new prototype is under `phase3/fenced`. Its signing and digest domains use `CausaLatch/Phase3/2s/<kind>/v1`. It binds the existing immutable policy and role-key pins into a new trust digest and pins that digest in each SQLite store identity. Existing 2R files, signed records, and receipts cannot open or verify as 2S data. No migration can infer a spent set from an older local image.

The fixture has four loopback services with separately enrolled TLS fingerprints and private fixture signer roles. The primary owns drafts and committed event records. Custody owns the reservation, one-shot grant, observation, and confirmation. Custody reads the primary directly through pinned TLS before reserving or granting, and independently reads the committed event before observing it. Requesters cannot supply event bytes to custody. The Witness and broker independently read the two vaults. The broker checks the requester's TLS identity, the confirmed history, and the committed local projection before signing.

The primary has no observation signing role or custody clock. The local qualification injects custody's UTC uncertainty interval and monotonic timer separately from primary operations. This qualifies the protocol against the controlled fixture clock, including a delayed primary write and a stalled UTC value. It does not certify production UTC or hardware independence. Test-only private signing keys simulate service roles. The requester still signs synthetic proposals using the existing TPM/CNG test key, with no software fallback for that key.

## Records and state transitions

Synthetically independent SQLite files use the reviewed store's `metadata` and `objects` schema. `objects.name` is the create-only primary key. The projection uses `projection(id, history, pending)` with a null pending field. Only a matching older projection can be replaced from confirmed vault history. All sequence keys use fixed-width lowercase hexadecimal. The same canonical object bytes are idempotent. An alternate object at an existing key is rejected.

| Durable record | Meaning |
| --- | --- |
| Primary `draft/<seq>` | Exact primary-signed proposed event. A draft conveys no spend or write permission. |
| Custody `fence/<seq>` | Custody-signed tuple binding the exact event hash, sequence, attempt, expiry, and signed event bytes. Created from a fresh primary view. |
| Primary `fence-pin/<seq>` | The independently signed fence as received by the primary. If custody later forgets or changes this fence, recovery stops. |
| Custody `grant/<seq>` and primary `grant-pin/<seq>` | A one-shot permission for the fenced bytes and a persistent custody time floor. A lost grant acknowledgement never authorizes a second grant. |
| Primary `event/<seq>` | The exact granted event bytes. This is the primary spend. A different hash cannot satisfy the grant even if it uses the same attempt. |
| Custody `observation/<seq>` | Custody's signature binds the grant hash, event hash, sequence, attempt, expiry, time interval and elapsed evidence or its absence. `IN_WINDOW` requires a live, independently read commitment and a conservative upper time bound inside the full authorization window. Otherwise it is `SPENT_UNCONFIRMED`. |
| Custody `confirmed/<seq>` | Durable confirmation of the complete signed fence, grant, and observation. Subsequent operations must extend this confirmed prefix. |

Primary and custody serve signed, nonce-bound views. Each replay validates strict records, sequencing, the original signed M1 authorization, policy and enrollment pins, uniqueness, predecessor hashes, the exact fence and grant, and the custody clock floor. The live observation uses custody's pre-grant elapsed-time origin. Its latest time is at least the grant's latest time plus the ceiling of the elapsed monotonic duration. Time regression or unavailability blocks positive observation, and a frozen UTC reading cannot hide elapsed time beyond the deadline. The timer origin is process-resident. Recovery cannot manufacture an `IN_WINDOW` observation after losing it.

## Recovery and receipt contract

- A draft or fence with no issued grant may resume against the same staged bytes while eligible. A conflicting draft cannot replace the fence.
- An issued grant followed by a missing primary event is `HOLD`. This includes a primary restored before the first custody copy. Even the original request cannot receive another write permit. This deliberately sacrifices availability if a process dies after the grant but before writing.
- A visible matching event with no durable timely custody observation is spent. Recovery records `SPENT_UNCONFIRMED` even if the restarted clock appears to be within the original validity window.
- A durable custody observation may be confirmed after restart. A matching confirmed prefix repairs an older Witness projection without a new spend. Old or divergent vault views that contradict retained pins or confirmed history block.
- **Receipt identity is immutable, with permitted re-signing.** `receipt_id` hashes the canonical receipt body before the ID is added. It binds the attempt, event, original policy, exact reservation and custody observation. An intact broker cache returns the same signed bytes. If that cache is lost, the same enrolled broker may re-sign the identical body after fresh verification of both vaults and the projection. The receipt ID and semantics cannot change. A `SPENT_UNCONFIRMED` attempt never gets a positive receipt.

## Reproduction and scope

```powershell
python -B -m unittest discover -s tools/tpm-authorization -p 'test_fenced_2s.py' -v
python -B -m unittest discover -s tools/tpm-authorization -v
```

Use the existing Windows TPM Python environment. The tests use disposable databases, separate TLS fixture roles, the existing TPM requester key, and explicit process exits. They do not establish production rollback resistance, power-loss durability, cloud retention, hardware attestation, or OS isolation. Shared filesystem administrators can attack both simulated vaults. The write-once and time boundaries require separate real deployment qualification. An ambiguous grant can remain held indefinitely. Automatic fence cancellation, failover, and execution are outside this milestone. See [SECURITY_TEST_REPORT.md](SECURITY_TEST_REPORT.md).
