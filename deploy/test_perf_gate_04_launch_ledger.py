import os
import sys
import threading
import unittest
from concurrent.futures import ThreadPoolExecutor
from unittest.mock import patch

import perf_gate_04_launch_ledger as ledger
import perf_gate_04_stage3_runner as runner


class FakeLedger:
    def __init__(self, source):
        self.lock = threading.Lock()
        self.commits = {source: {"tree": {"sha": "b"*40}}}
        self.refs = {}
        self.barrier = None
        self.protected = True

    def require_protection(self, ref):
        if not self.protected:
            raise ValueError("required consumed-ref protection is not active")

    def commit(self, sha):
        return self.commits[sha]

    def create_commit(self, parent, tree, message):
        with self.lock:
            sha = f"{len(self.commits):040x}"
            self.commits[sha] = {"parents": [{"sha": parent}], "tree": {"sha": tree}, "message": message}
        return sha

    def create_ref(self, ref, sha):
        if self.barrier:
            self.barrier.wait(timeout=5)
        with self.lock:
            if ref in self.refs:
                raise ledger.LedgerHTTPError(422)
            self.refs[ref] = {"ref": ref, "object": {"type": "commit", "sha": sha}}

    def read_ref(self, ref):
        return self.refs[ref]


class LaunchLedgerTests(unittest.TestCase):
    def setUp(self):
        self.sha = "a"*40
        self.launch = ledger.Launch(self.sha, "123")
        self.api = FakeLedger(self.sha)

    def test_duplicate_even_for_same_run_cannot_adopt_existing_receipt(self):
        receipt = ledger.consume(self.api, self.launch)
        with self.assertRaisesRegex(ledger.LedgerHTTPError, "422"):
            ledger.consume(self.api, self.launch)
        self.assertEqual(ledger.verify(self.api, self.launch, receipt), receipt)

    def test_deleted_and_recreated_tag_uses_the_same_consumed_ref(self):
        tag = "refs/tags/"+ledger.PREFIX+self.sha
        self.api.create_ref(tag, self.sha)
        receipt = ledger.consume(self.api, self.launch)
        del self.api.refs[tag]
        self.api.create_ref(tag, self.sha)
        rerun = ledger.Launch(self.sha, "124")
        self.assertEqual(rerun.ref, self.launch.ref)
        with self.assertRaisesRegex(ledger.LedgerHTTPError, "422"):
            ledger.consume(self.api, rerun)
        with self.assertRaisesRegex(ValueError, "does not belong"):
            ledger.verify(self.api, rerun, receipt)

    def test_concurrent_creates_have_one_winner(self):
        self.api.barrier = threading.Barrier(2)
        other = ledger.Launch(self.sha, "124")
        with ThreadPoolExecutor(max_workers=2) as pool:
            competing = [pool.submit(ledger.consume, self.api, launch) for launch in (self.launch, other)]
            successes, conflicts = [], []
            for launch, future in zip((self.launch, other), competing, strict=True):
                try:
                    successes.append((launch, future.result(timeout=5)))
                except ledger.LedgerHTTPError as error:
                    conflicts.append(error.status)
        self.assertEqual(conflicts, [422])
        self.assertEqual(len(successes), 1)
        winner, marker = successes[0]
        self.assertEqual(ledger.verify(self.api, winner, marker), marker)

    def test_denied_write_and_lost_create_response_fail_closed(self):
        with patch.object(self.api, "create_ref", side_effect=ledger.LedgerHTTPError(403)):
            with self.assertRaisesRegex(ledger.LedgerHTTPError, "403"):
                ledger.consume(self.api, self.launch)
        self.assertNotIn(self.launch.ref, self.api.refs)
        create = self.api.create_ref

        def lose_response(ref, sha):
            create(ref, sha)
            raise OSError("response lost")

        with patch.object(self.api, "create_ref", side_effect=lose_response):
            with self.assertRaisesRegex(OSError, "response lost"):
                ledger.consume(self.api, self.launch)
        with self.assertRaisesRegex(ledger.LedgerHTTPError, "422"):
            ledger.consume(self.api, ledger.Launch(self.sha, "124"))

    def test_missing_or_mismatched_readback_never_authorizes(self):
        with patch.object(self.api, "read_ref", side_effect=ledger.LedgerHTTPError(404)):
            with self.assertRaisesRegex(ledger.LedgerHTTPError, "404"):
                ledger.consume(self.api, self.launch)
        with self.assertRaisesRegex(ValueError, "does not point"):
            ledger.verify(self.api, self.launch, "c"*40)
        with self.assertRaisesRegex(ValueError, "missing or invalid"):
            ledger.verify(self.api, self.launch, "")

    def test_unprotected_ref_neither_consumes_nor_verifies(self):
        self.api.protected = False
        with self.assertRaisesRegex(ValueError, "protection is not active"):
            ledger.consume(self.api, self.launch)
        self.assertFalse(self.api.refs)
        self.assertEqual(len(self.api.commits), 1)
        self.api.protected = True
        receipt = ledger.consume(self.api, self.launch)
        self.api.protected = False
        with self.assertRaisesRegex(ValueError, "protection is not active"):
            ledger.verify(self.api, self.launch, receipt)

    def test_effective_rules_must_include_all_pinned_protections(self):
        github = ledger.GitHubLedger("synthetic")
        active = [{"type": rule, "ruleset_id": ledger.RULESET_ID}
                  for rule in sorted(ledger.PROTECTION_RULES)]
        foreign = [rule | {"ruleset_id": 1} for rule in active]
        for rules in ([], active[:-1], foreign):
            with self.subTest(rules=rules), patch.object(github, "request", return_value=rules):
                with self.assertRaisesRegex(ValueError, "protection is not active"):
                    github.require_protection(self.launch.ref)
        with patch.object(github, "request", return_value=active) as request:
            github.require_protection(self.launch.ref)
            request.assert_called_once_with(
                "GET", "/rules/branches/perf-gate-04-stage3-consumed%2F" + self.sha, 200)

    def test_runner_stops_before_plan_when_receipt_verification_fails(self):
        tag = ledger.PREFIX+self.sha
        env = {"GITHUB_SHA":self.sha,"GITHUB_REF":"refs/tags/"+tag,"GITHUB_REF_NAME":tag,
               "GITHUB_RUN_ATTEMPT":"1","GITHUB_RUN_ID":"123","GITHUB_REPOSITORY":ledger.REPOSITORY,
               "LAUNCH_LEDGER_TOKEN":"test-token","LAUNCH_LEDGER_RECEIPT":"c"*40}
        argv = ["runner","run","--seed","0","--scratch","unused","--evidence","unused/out",
                "--preflight","unused/preflight.json"]
        with (patch.dict(os.environ,env,clear=True),patch.object(sys,"argv",argv),
              patch.object(runner,"verify",side_effect=ValueError("unverified receipt")),
              patch.object(runner,"Scratch") as scratch,patch.object(runner.subprocess,"run") as command,
              patch.object(sys,"stderr")):
            self.assertEqual(runner.main(),1)
            scratch.assert_not_called()
            command.assert_not_called()
