"""Witness-side validation from signed evidence and independently provided trust inputs."""

from authorize import require
from .policy import context_matches, decision, validate_request
from .wire import decode, verify_envelope


def verify_proposal(policy, snapshot, time, authority_peer, requester_peer, envelope):
    body, principal = verify_envelope("journal_proposal", envelope, policy.enrollments)
    context_matches(policy, body)
    require(principal == authority_peer == policy.authority_id, "proposal authority does not match authenticated peer")
    require(body["seq"] == f"{snapshot.sequence + 1:016x}"
            and body["previous_entry_hash"] == snapshot.head, "proposal does not extend the supplied head")
    operation_id = validate_request(policy, body["payload"], requester_peer, snapshot, time)
    require(body["operation_id"] == operation_id, "conflicting proposal operation identity")
    return operation_id

def validate(policy, snapshot, time, authority_peer, requester_peer, proposal):
    return decision("witness", lambda: verify_proposal(policy, snapshot, time, authority_peer,
                                                       requester_peer, decode(proposal)))
