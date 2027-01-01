# Phase 3 Milestone 1 wire protocol

This separate Python package implements offline validation of synthetic authorization messages. It has no network server, journal writer, GitHub connection, or execution interface. A `validated` report always has `consumption_committed=false` and `execution_allowed=false`.

## Wire format

Send RFC 8785 canonical JSON bytes. The encoder and validator share the existing pinned JCS dependency. Reject duplicate members, noncanonical encoding, unknown fields, unsupported versions, and inputs over the existing 64 KiB JSON cap. The version inside this Phase 3 protocol is `1`. All signed envelopes contain exactly `body`, `key_id`, and `signature`. Hashes and random 256-bit nonces use 64 lowercase hex characters. Epoch and proposal sequence use 16 lowercase hex characters. Timestamps use positive, JSON-safe integer UTC seconds. Identifiers are ASCII alphanumeric with `.`, `_`, and `-` permitted after the initial character, up to 80 characters.

| Message | Required body fields beyond `version`, `journal_id`, `epoch`, `policy_hash` | Signer role |
| --- | --- | --- |
| `challenge` | `authority_id`, `witness_id`, `requester_id`, `operation_id`, `approved_target_hash`, `challenge_nonce`, `issued_at`, `expires_at` | Authority |
| `request` | `challenge_hash`, `requester_id`, `client_key_id`, `operation_id`, `manifest_nonce`, `target`, `issued_at`, `expires_at` | Client |
| `operator_approval` | `request_hash`, `operation_id`, `requester_id`, `approver_id`, `decision`, `issued_at`, `expires_at` | Independent operator |
| `journal_proposal` | `seq`, `previous_entry_hash`, `event_type`, `operation_id`, `payload` | Authority |

`target` contains exactly `repository`, `commit`, `action`, `workflow`, `benchmark_configuration`, and `fixtures`. The prototype binds `bala-coder-dev/causalatch`, a full 40-character lowercase commit SHA, and the synthetic action label `stage3-campaign`. The workflow, configuration, and each fixture are `{path, sha256}`. Fixture paths are sorted, and all target paths are relative, distinct even under ASCII case folding, and exclude Windows reserved names. Target descriptors are supplied as trusted policy inputs. This milestone does not prove that a digest came from a particular Git checkout or that the fixture inventory is complete.

Approval `decision` must be `approve`. A proposal has `event_type=CONSUME` and carries exactly the three signed envelopes as `payload.challenge`, `payload.request`, and `payload.approval`. It must name the next supplied sequence and exact predecessor. Proposal validation has no append or vote side effect.

## Domains and validation

The signing digest is `SHA256(ASCII("CausaLatch/Phase3/" + kind + "/v1") || 0x00 || JCS(body))`. ECDSA P-256 signatures are fixed-width `r || s`, encoded as unpadded base64url. Decoding is followed by exact re-encoding to reject nonzero padding bits and aliases. `target`, `operation`, `policy`, `challenge-envelope`, and `request-envelope` are distinct digest labels using the same framing. The challenge hash binds the complete signed challenge envelope. Approval binds the complete signed request envelope and its requester and operation. The operation digest binds `journal_id` and the canonical target, excluding key, nonce, and epoch. The policy digest binds the journal, epoch, service identities, approved target, and enrolled identity, role, and SPKI fingerprint for every allowed key.

The client opens the existing Windows `CausaLatch-TPM-Test` key through the Phase 2 CNG implementation. It checks the returned public fingerprint against its local enrollment before signing. Validators accept only enrolled P-256 keys with the message’s expected role and reject enrollment of one principal in conflicting roles or reuse of a public key across key IDs. The operator signer must match the declared approver and differ from the requester. No service-role private key or software signing fallback exists in the source package. Tests use ephemeral software keys solely as synthetic Authority and operator identities. The independent Node/OpenSSL vector contains only a public key and signature.

Authority validates the individual message bytes. Witness validates the signed proposal and independently revalidates all three enclosed messages against its own policy, authenticated peer inputs, clock interval, and supplied snapshot. Both paths share pure protocol rules. Witness takes no Authority decision report as input. These are separate validation modules running in one local test process, with no proof of separate production administration.

The explicit `TimeWindow` input models trusted UTC with maximum two-second uncertainty. Every applicable validity interval must contain the entire supplied interval. Challenge duration is capped at 120 seconds, and request and approval duration at 600 seconds. Request issuance cannot predate challenge issuance, and approval issuance cannot predate request issuance. Milestone 1 does not acquire or persist trusted time. The local `Snapshot` input models known challenge nonces, manifest nonces, operations and head. Validators reject known replays against that view. They do not reserve, consume, advance, or recover any state.

## Reproduction on Windows

Use the Phase 2 Python 3.12 environment and the provisioned current-user test key.

```powershell
python -B -m unittest discover -s tools/tpm-authorization -v
```

The complete suite runs the 30 Phase 2 tests and all Phase 3 tests. See [SECURITY_TEST_REPORT.md](SECURITY_TEST_REPORT.md) for the recorded run and threat model.

Milestone 2 adds a separate local Witness journal and journal-backed receipts. The Milestone 1 validation reports retain their original semantics. See [MILESTONE2.md](MILESTONE2.md) for the storage contract, crash recovery, and rollback limits.
