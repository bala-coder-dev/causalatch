# Milestone 1 security test report

Baseline `73fb4ab6e77e5cdec7760287022470fb430d1cfd`. The complete local Windows suite passed **48 tests with zero skips**. All 30 Phase 2 cases passed and 18 new cases passed. `pip check` found no broken requirements. The positive Phase 3 path opened the existing current-user TPM/CNG key, signed synthetic data, and both validators independently verified it. The verifier also accepted a fixed approval vector generated with Node v26.13.1 and OpenSSL 3.5.9.

| Adversarial case | Verified result |
| --- | --- |
| Modified manifest, wrong signature domain, wrong key role | Rejected. The Witness also rejected an altered request inside a correctly signed Authority proposal. |
| Unknown fields, duplicate members, noncanonical JSON, invalid signature encoding | Rejected before a validated report. The signature encoding test includes a padding-bit alias. |
| Expired challenge, excessive time uncertainty, expired operator approval | Rejected. An approval for a different request digest was also rejected by both validators. |
| Wrong Authority or Witness identity, mismatched Authority peer, stale epoch | Rejected. Changing epoch did not change the logical operation identity in the test. |
| Requester impersonation, self-approval, TPM signature without operator approval | Rejected. Enrollment also prevents a principal from holding both requester and operator roles. |
| Authority-signed proposal for an arbitrary target | Rejected even with valid client and operator signatures for that arbitrary target. An Authority acceptance report did not override a different Witness policy. |
| Existing challenge nonce, manifest nonce, operation, conflicting proposal identity or predecessor | Rejected against the independently supplied view. |
| Phase 2 manifest submitted to Phase 3 | Rejected by both validators. |

## Threat model update

- **Malicious requester or compromised workstation.** A holder of the TPM key may sign bytes through CNG. The verifier still requires the separately enrolled operator to approve the exact request and locally configured target. This prototype has no production human identity provider or TPM attestation. A verifier can establish which enrolled public key signed, and the local Windows test establishes which provider path the prototype exercised.
- **Compromised Authority.** Its signature does not suffice. The local Witness module revalidates the enrolled identities, pinned target, operator signature, expiry, predecessor, and replay state using separately constructed inputs. This tests the protocol decision boundary and does not establish separately administered infrastructure.
- **Compromised Witness, administrator, or trust distributor.** The modules trust authenticated-peer identifiers, public-key enrollment, policy, time, and snapshot supplied by their caller. Changing those trusted inputs or replacing both validators is outside this milestone’s protection. Service authentication and governance-controlled provisioning remain future work.
- **Replay or restored state.** A known replay is rejected against the supplied snapshot. Repeating a valid call with an unchanged empty snapshot can return `validated` again. Such a report has no reservation, consumption, or execution semantics. Rollback resistance and concurrent one-time consumption require the independent journal in Milestone 2.
- **Missing or changed execution input.** Phase 3 validates the descriptor and digests pinned in policy. It does not capture real benchmark artifacts, verify their later use, launch a workflow, or provide an execution gate.
