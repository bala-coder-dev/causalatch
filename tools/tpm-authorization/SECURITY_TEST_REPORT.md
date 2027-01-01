# Local Phase 1 security test report

The Windows test suite completed with **20 passed, zero skipped** using Python 3.12 and the provisioned current-user `CausaLatch-TPM-Test` key. All authorizations and input files were synthetic. Reproduce with `python -B -m unittest discover -s tools/tpm-authorization -v` in the environment documented in the README.

| Check | Observed result |
| --- | --- |
| Real CNG signing, reopen, independent public verification | Accepted. Reopening returned the same P-256 public-key fingerprint. |
| Modified commit, workflow, fixture, and benchmark configuration | Rejected by independent input binding. Mutating the signed commit or signature also failed signature verification. |
| Malformed or noncanonical envelope and wrong pinned key | Rejected. |
| Before issuance and at the expiry boundary | Rejected. The same fresh authorization was accepted before expiry. |
| Nonce reuse and newly signed duplicate authorization | Rejected. A four-way simultaneous verification produced one acceptance and three replay rejections. |
| Missing or corrupt replay database | Rejected. Verification did not create the missing database or replace the corrupt fixture. |
| Missing key, disallowed provider and unsupported implementation | Real CNG rejected a nonexistent key. Tests also rejected a software provider, simulated provider unavailability, and unsupported implementation flags. |
| Export policy | Real `NCryptGetProperty` returned `Export Policy = 0` on two independent opens. Injected nonzero policy was rejected. No private export was requested. |

The separate CLI smoke test opened the key, wrote a public PEM, signed a manifest, and verified it in a fresh process. The signed authorization reported `accepted` for inputs SHA-256 `5aa52a4df8bb15d8d9a66a3daf12d2f7c64d227492b0b4d08657d264a22b2d87`. A second verification process returned exit status 1 and `reused nonce` using the same ledger. The public-key SHA-256 fingerprint of DER SubjectPublicKeyInfo was `8fa2bb70a9c8f35e4d6346fa3060f2b1381fa79f9f100bcbe6696647cd735347`.

The Platform KSP reported hardware implementation flags `0x1` and a current-user key type. This is local provider evidence. Hardware attestation and absolute private-key non-exportability remain unestablished. See the README for the local trust, clock, and replay-storage assumptions.
