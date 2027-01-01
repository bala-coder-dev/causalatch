"""Create a Phase 3 request using only the provisioned current-user CNG key."""

import json
import secrets

from authorize import public_identity, require
from cng import KEY_ID, PlatformKey
from .policy import validate_challenge
from .wire import decode, object_hash, signed_envelope, validate_body


def sign_request(policy, requester, challenge_raw, time):
    challenge = decode(challenge_raw)
    body = validate_challenge(policy, challenge, requester, time)
    enrollment = policy.enrollments.get(KEY_ID)
    require(enrollment is not None and enrollment.role == "client" and enrollment.principal == requester,
            "TPM test key is not enrolled for this client")
    request = dict(policy.context) | {"challenge_hash": object_hash("challenge-envelope", challenge).hex(),
                                      "requester_id": requester, "client_key_id": KEY_ID,
                                      "operation_id": policy.operation_id, "manifest_nonce": secrets.token_hex(32),
                                      "target": json.loads(policy.target_bytes), "issued_at": time.earliest,
                                      "expires_at": body["expires_at"]}
    validate_body("request", request)
    with PlatformKey() as key:
        require(public_identity(key.public_key) == public_identity(enrollment.public), "TPM public key pin mismatch")
        signature = key.sign_sha256(object_hash("request", request))
    return signed_envelope("request", request, KEY_ID, signature)
