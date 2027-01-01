# Milestone 2R local simulator security test report

Implementation base `ad0aa95a57f85a96c4f39524e097f0063fc18114` retains M2 and the approved M1 protocol. The Windows regression suite ran **71 tests, all passed, zero skipped**. All 60 pre-existing tests were retained. The positive Phase 3 paths use the existing Windows Platform KSP test key. `pip check` found no broken requirements. No AWS resources, KMS keys, TPM NV modifications, execution authorizations, or benchmarks were used.

| Adversarial case | Observed result |
| --- | --- |
| Competing creates and duplicate identities | Two competing valid proofs produced one winner for the shared slot. The losing operation required a new signed proposal for the following sequence. A consumed operation ID and either reused nonce were rejected against the later head. |
| Lost primary acknowledgement and custody outage | No positive receipt while unconfirmed. After custody returned, recovery confirmed the same attempt and left one primary event. |
| Older projection and older primary images | The stale projection was rebuilt from authenticated history. A primary restored behind custody and a divergent local projection were blocked. |
| Divergent valid histories | Two separately valid signed histories based on the same genesis were generated. Replacing custody with the alternate history prevented recovery and confirmation. |
| Altered verification time, rehashed projection, and forged receipt | Signature validation failed. Recomputing a local event reference could not reconstruct a valid primary or Witness assertion. |
| Key substitution and stale head response | Replaced broker public-key enrollment, a substituted signing key, and a replayed observation with the wrong challenge nonce were rejected. |
| Expiry during delayed write | The primary write was delayed past expiry. The record became `SPENT_UNCONFIRMED`, and the broker rejected receipt issuance. An expired unsent preparation was cleared. An expired attempt with a durable in-flight marker and absent event remained `HOLD`. |
| Authority and requester access | The enrolled Authority certificate was denied direct vault access. A different enrolled requester certificate could not submit or re-prepare the first requester's proof. These are TLS endpoint tests. They do not prove separate Windows account ACLs. |
| Real process termination and lost receipt delivery | Windows child processes exited at nine boundaries. Exits through the pre-PUT boundary reopened with zero primary events. Exits from the event commit onward reopened with one. Recovery converged to one spend. A stored receipt lost before delivery was returned byte-for-byte. |

The crash boundaries are broker prepare, projection prepare, projection in-flight marker, before primary PUT, primary event commit, primary decision commit, custody append, projection confirmation, and receipt storage. The Windows log records the exit code and recovered primary state for each. The local process tests establish neither power-loss durability nor real cloud retention guarantees.

## Residual threats and deployment limits

The simulator demonstrates independent protocol histories and key roles on a shared workstation. A local administrator or attacker with access to both simulated vault databases and the fixture signers can defeat the assumed separation. Real rollback resistance, an independently trustworthy clock, production key enrollment, and OS-level denial of Authority access to Witness storage and key material remain unestablished. Physical deletion, loss of both histories, or rollback of all trust inputs require a separately qualified recovery design. No partial or successful report permits execution. No hardware attestation claim is made.

The exact Windows command and simulator storage and recovery contracts are in [PROTOCOL.md](PROTOCOL.md).
