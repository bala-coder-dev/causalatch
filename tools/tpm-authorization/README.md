# CausaLatch local TPM authorization prototype

This prototype signs synthetic authorization manifests with the existing Windows current-user `CausaLatch-TPM-Test` key. It has no GitHub, launch-ledger, or benchmark integration. Keep this test key and its trust pin separate from any future release key.

## Format and validation

`cng.py` calls Windows CNG directly through Python `ctypes`. It opens only Microsoft Platform Crypto Provider, checks the provider implementation flags and the key's reported scope and export policy, and reads an ECDSA P-256 **public** blob. It calls `NCryptSignHash` over SHA-256 of the protocol domain plus the RFC 8785 manifest bytes. The signature is a fixed-width P-256 `r || s` value encoded as unpadded base64url. The verifier uses `cryptography` and a separately supplied public PEM and SHA-256 fingerprint of its DER SubjectPublicKeyInfo. It never opens CNG during verification.

The manifest binds the protocol purpose, key ID, public-key fingerprint, CSPRNG nonce, issue and expiry timestamps, exact repository and commit, and SHA-256 of the canonical input map. The map names the workflow and benchmark configuration and lists every supplied fixture with the SHA-256 of its raw bytes. Changes to line endings change those hashes. Verification independently rebuilds the map from the expected specification and files. Supply the expected commit and fixture inventory from a trusted source. The prototype does not prove that a directory corresponds to a Git commit, that a fixture list is complete, or that GitHub has approved a workflow.

The signed envelope must itself be RFC 8785 canonical UTF-8 without a trailing newline. Duplicate members, unknown envelope and manifest fields, and invalid signature encodings are rejected. The default lifetime is five minutes and the maximum is ten minutes. Each successful verification consumes both its nonce and the input-map digest in an atomic SQLite transaction. A newly signed manifest for the same inputs is also rejected by that ledger. Rejected signatures and mismatched inputs do not consume a nonce. Keep one existing ledger for all checks in a trust domain. Never initialize a replacement to recover a lost ledger.

Phase 2 validates the expected ledger schema in the consume transaction and checks each input for changes while it is being hashed. See the [Phase 2 security review](PHASE2_SECURITY_REVIEW.md) for trust-pin provisioning, proposed rotation and recovery, and the limits of local replay protection.

## Local reproduction

Run from `D:\CausaLatch` with Python 3.12 on Windows as the user who owns the existing key. These commands create an isolated environment and synthetic files in `%TEMP%`.

```powershell
$demo = New-Item -ItemType Directory (Join-Path $env:TEMP ('causalatch-tpm-' + [guid]::NewGuid().ToString('N')))
$tool = 'tools/tpm-authorization/authorize.py'
python -m venv (Join-Path $demo.FullName '.venv')
$python = Join-Path $demo.FullName '.venv/Scripts/python.exe'
& $python -m pip install -r tools/tpm-authorization/requirements.txt
& $python -B -m unittest discover -s tools/tpm-authorization -v

$root = Join-Path $demo.FullName 'inputs'
New-Item -ItemType Directory $root | Out-Null
Set-Content -LiteralPath "$root/workflow.yml" -Value '# synthetic workflow'
Set-Content -LiteralPath "$root/benchmark.json" -Value '{"synthetic":true}'
Set-Content -LiteralPath "$root/fixture.txt" -Value 'synthetic fixture'
$spec = Join-Path $demo.FullName 'spec.json'
$specJson = @{repository='bala-coder-dev/causalatch'; commit=('1' * 40); workflow='workflow.yml';
  benchmark_config='benchmark.json'; fixtures=@('fixture.txt')} | ConvertTo-Json
[IO.File]::WriteAllText($spec, $specJson)
$public = Join-Path $demo.FullName 'public.pem'
$ledger = Join-Path $demo.FullName 'replay.sqlite'
$signed = Join-Path $demo.FullName 'authorization.json'
& $python -B $tool inspect-key --public-key $public
& $python -B $tool init-ledger --ledger $ledger
& $python -B $tool sign --root $root --spec $spec --authorization $signed

# Pin the fingerprint from a trusted record. This is the Phase 1 machine's test-key pin.
$pin = '8fa2bb70a9c8f35e4d6346fa3060f2b1381fa79f9f100bcbe6696647cd735347'
& $python -B $tool verify --root $root --spec $spec --authorization $signed --public-key $public --fingerprint $pin --ledger $ledger
# Running the same verification again returns a structured rejection with "reused nonce".
```

## Threat model and limits

- The verifier trusts its explicitly pinned public key, CausaLatch repository identity, independently supplied specification and input directory, local clock, and replay ledger path. Keep specification and input files stable while hashing. The local OS and the current user are trusted.
- A modified signed manifest fails signature validation. A changed workflow, fixture, benchmark configuration, or expected commit fails the independently computed binding. Signature verification alone does not convey authorization for any GitHub action.
- SQLite serializes concurrent local consumers. Replay protection survives ordinary process restarts with the same intact database and journal. A privileged operator can replace or roll back the ledger or change the clock. There is no rollback-resistant clock or cross-host replay protection.
- CNG `Export Policy = 0` is the provider's reported policy, checked on each reopen with `NCryptGetProperty`. The implementation requests only a public blob. No private-export path is exercised. These checks do not establish hardware attestation, absolute non-exportability, or protection against a compromised Windows account using the signing key through CNG.
