"""Authority-side validation of individually supplied canonical messages."""

from .policy import decision, validate_request
from .wire import decode


def validate(policy, snapshot, time, requester_peer, challenge, request, approval):
    def check():
        payload = {"challenge": decode(challenge), "request": decode(request),
                   "approval": None if approval is None else decode(approval)}
        return validate_request(policy, payload, requester_peer, snapshot, time)

    return decision("authority", check)
