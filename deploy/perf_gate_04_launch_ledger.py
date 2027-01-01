"""Create and verify durable, create-only receipts for Stage 3 launch tags."""

import json
import os
import re
import sys
from dataclasses import dataclass
from pathlib import Path
from urllib.error import HTTPError
from urllib.parse import quote
from urllib.request import HTTPRedirectHandler, Request, build_opener

REPOSITORY = "bala-coder-dev/causalatch"
PREFIX = "perf-gate-04-stage3-launch-"
LEDGER = "refs/heads/perf-gate-04-stage3-consumed/"
IMPLEMENTATION = "refs/heads/experiment/perf-gate-04-stage3-campaign-impl"
RULESET_ID = 31028714
PROTECTION_RULES = {"deletion", "update", "non_fast_forward"}
MESSAGE = "PERF-GATE-04 Stage 3 launch consumed\n\n"
SHA = re.compile(r"[0-9a-f]{40}\Z")
RUN = re.compile(r"[1-9][0-9]*\Z")


def launch_authorized(env):
    sha = env.get("GITHUB_SHA", "")
    tag = env.get("GITHUB_REF_NAME", "")
    return (SHA.fullmatch(sha) is not None and tag == PREFIX + sha
            and env.get("GITHUB_REF") == "refs/tags/" + tag and env.get("GITHUB_RUN_ATTEMPT") == "1")


@dataclass(frozen=True)
class Launch:
    commit: str
    run_id: str

    @classmethod
    def from_env(cls, env):
        run_id = env.get("GITHUB_RUN_ID", "")
        if not launch_authorized(env) or env.get("GITHUB_REPOSITORY") != REPOSITORY or not RUN.fullmatch(run_id):
            raise ValueError("launch identity rejected")
        return cls(env["GITHUB_SHA"], run_id)

    @property
    def ref(self):
        return LEDGER + self.commit

    def evidence(self):
        return {"commit": self.commit, "run_id": self.run_id, "run_attempt": 1,
                "tag": PREFIX + self.commit, "repository": REPOSITORY}


class LedgerHTTPError(RuntimeError):
    def __init__(self, status):
        super().__init__(f"GitHub ledger HTTP {status}")
        self.status = status


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class GitHubLedger:
    def __init__(self, token):
        if not token:
            raise ValueError("missing ledger credential")
        self.token = token
        self.opener = build_opener(NoRedirect())

    def request(self, method, path, expected, body=None):
        data = json.dumps(body).encode() if body is not None else None
        req = Request(f"https://api.github.com/repos/{REPOSITORY}{path}", method=method, data=data,
                      headers={"Authorization": "Bearer " + self.token, "Accept": "application/vnd.github+json",
                               "X-GitHub-Api-Version": "2026-03-10", "Content-Type": "application/json"})
        try:
            with self.opener.open(req, timeout=20) as response:
                if response.status != expected:
                    raise LedgerHTTPError(response.status)
                return json.load(response) if expected != 204 else None
        except HTTPError as error:
            raise LedgerHTTPError(error.code) from None

    def commit(self, sha):
        commit = self.request("GET", f"/git/commits/{sha}", 200)
        if commit["sha"] != sha:
            raise ValueError("GitHub returned a different ledger commit")
        return commit

    def create_commit(self, parent, tree, message):
        sha = self.request("POST", "/git/commits", 201,
                           {"parents": [parent], "tree": tree, "message": message})["sha"]
        if not SHA.fullmatch(sha):
            raise ValueError("GitHub returned an invalid ledger commit identity")
        return sha

    def read_ref(self, ref):
        return self.request("GET", "/git/ref/" + ref.removeprefix("refs/"), 200)

    def create_ref(self, ref, sha):
        result = self.request("POST", "/git/refs", 201, {"ref": ref, "sha": sha})
        check_ref(result, ref, sha)

    def require_protection(self, ref):
        branch = quote(ref.removeprefix("refs/heads/"), safe="")
        rules = self.request("GET", f"/rules/branches/{branch}", 200)
        effective = {rule["type"] for rule in rules if rule.get("ruleset_id") == RULESET_ID}
        if not PROTECTION_RULES <= effective:
            raise ValueError("required consumed-ref protection is not active")


def check_ref(record, ref, sha):
    if record["ref"] != ref or record["object"]["type"] != "commit" or record["object"]["sha"] != sha:
        raise ValueError("consumption ref does not point to the expected audit commit")


def consume(api, launch):
    api.require_protection(launch.ref)
    tree = api.commit(launch.commit)["tree"]["sha"]
    marker = api.create_commit(launch.commit, tree, MESSAGE + json.dumps(launch.evidence(), sort_keys=True))
    # POST is create-only. Conflict, a lost response or any verification error
    # fails this run. An existing ref is never adopted as a successful claim.
    api.create_ref(launch.ref, marker)
    return verify(api, launch, marker)


def verify(api, launch, marker):
    if not SHA.fullmatch(marker):
        raise ValueError("missing or invalid consumption receipt")
    api.require_protection(launch.ref)
    check_ref(api.read_ref(launch.ref), launch.ref, marker)
    record = api.commit(marker)
    if ([parent["sha"] for parent in record["parents"]] != [launch.commit]
            or record["tree"]["sha"] != api.commit(launch.commit)["tree"]["sha"]
            or not record["message"].startswith(MESSAGE)
            or json.loads(record["message"][len(MESSAGE):]) != launch.evidence()):
        raise ValueError("consumption receipt does not belong to this launch run")
    return marker


def main():
    try:
        launch = Launch.from_env(os.environ)
        api = GitHubLedger(os.environ.get("LAUNCH_LEDGER_TOKEN", ""))
        check_ref(api.read_ref(IMPLEMENTATION), IMPLEMENTATION, launch.commit)
        marker = consume(api, launch)
        with Path(os.environ["GITHUB_OUTPUT"]).open("a", encoding="utf-8") as output:
            output.write(f"receipt={marker}\n")
        print(f"Launch consumed with audit commit {marker}")
    except (OSError, KeyError, ValueError, RuntimeError) as error:
        print(f"Launch consumption failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
