#!/bin/sh
set -eu
# Disposable Linux CI fixtures. The passwords are synthetic and masked by CI.
case "$1" in
    configure)
        : "${CAUSALATCH_AUTH_ROOT:?}" "${CAUSALATCH_AUTH_ANCHOR_DIR:?}"
        sudo install -d -o 65531 -g 65531 -m 0700 "$CAUSALATCH_AUTH_ROOT/state" "$CAUSALATCH_AUTH_ROOT/admin" "$CAUSALATCH_AUTH_ANCHOR_DIR"
        sudo install -d -o 65531 -g 65530 -m 0750 "$CAUSALATCH_AUTH_ROOT/public"
        go build -o "$(dirname "$CAUSALATCH_AUTH_ROOT")/operator-admin" .
        ;;
    init)
        shift
        docker compose "$@" run --build --rm --no-deps auth operator-auth init
        ;;
    provision)
        shift
        : "${CAUSALATCH_CONSOLE_PASSWORD:?}"
        admin="$(dirname "$CAUSALATCH_AUTH_ROOT")/operator-admin"
        for attempt in $(seq 1 30); do
            if docker compose "$@" exec -T auth test -S /auth-admin/admin.sock; then
                break
            fi
            sleep 1
        done
        printf '%s' "$CAUSALATCH_CONSOLE_PASSWORD" |
            sudo "$admin" operator-auth create -admin "$CAUSALATCH_AUTH_ROOT/admin" -name alice
        if [ -n "${CAUSALATCH_SECOND_OPERATOR_PASSWORD:-}" ]; then
            printf '%s' "$CAUSALATCH_SECOND_OPERATOR_PASSWORD" |
                sudo "$admin" operator-auth create -admin "$CAUSALATCH_AUTH_ROOT/admin" -name bob
        fi
        ;;
    wait)
        python3 - <<'PY'
import json
import os
import time
import urllib.request
import urllib.error

origin = "http://127.0.0.1:8090"
data = json.dumps({"username": "alice", "password": os.environ["CAUSALATCH_CONSOLE_PASSWORD"]}).encode()
for _ in range(70):
    request = urllib.request.Request(
        origin + "/api/v1/session", data,
        {"Origin": origin, "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(request, timeout=5) as reply:
            if reply.status == 204:
                break
    except urllib.error.HTTPError as e:
        if e.code not in (429, 503):
            raise SystemExit(f"unexpected console login status {e.code}") from None
    except urllib.error.URLError:
        pass
    time.sleep(5)
else:
    raise SystemExit("console did not enter service after its startup hold")
PY
        ;;
    *) exit 2 ;;
esac
