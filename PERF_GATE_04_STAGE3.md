# PERF-GATE-04 Stage 3 — controlled Linux shadow campaign

## Safety boundary

This branch contains orchestration only. Reports remain production_qualification=false.
No launch tag is created by implementation. Campaign execution requires a
separate approval and a tag named perf-gate-04-stage3-launch-<full-commit-sha>.
The tag must point to the current implementation-branch HEAD and the workflow
must be attempt 1. Branch pushes and workflow reruns cannot start collection.

Before the campaign job, a short admission job checks the tag and implementation
tip and atomically creates `refs/heads/perf-gate-04-stage3-consumed/<commit>`.
The marker points to an audit commit with the original tree and launch commit
as parent. Its message identifies the repository, tag, workflow run and
attempt. The marker survives deletion and recreation of the launch tag.
Only admission has `contents: write`. The campaign has `contents: read` and
verifies the exact audit commit and run identity from GitHub before planning.
The ledger token is removed from the environment before subprocesses start.

A duplicate, denied write, missing receipt or ambiguous response blocks the
campaign. Once the ref is created, a failed or cancelled run still consumes
that launch identity. Active repository ruleset `31028714` blocks deletion,
updates and non-fast-forward pushes under the consumed-ref namespace. It
allows creation and has no bypass actors. Admission and campaign read-back
require all three effective rules from that ruleset. An unavailable, empty or
incomplete rules response blocks the run. Administrators who can edit rulesets
must preserve this policy. Workflow concurrency serializes runs. The create-only
repository ref enforces exclusion even if two admission attempts contend.
GitHub loads a tag-push workflow from the tagged revision. Only trusted release
operators may have write access for this deployment. The implementation-tip
check runs before checkout and again at admission, but it is enforced by the
workflow, not by a repository tag ruleset. Recheck collaborators and protection
before approving a launch. The current receipt rules endpoint exposes effective
rule types to job tokens; an administrative check verifies the bypass list.

PRs targeting the Stage 3 implementation branch run all three regression suites
on GitHub's PR merge commit on Ubuntu 24.04 and Windows. Historical replay uses
the preserved checksum-verified artifact. The campaign remains tag-only and
runs the ledger regression suite during preflight.

## Frozen inputs

- Stage 1: 6610053b49e86257cb8a3921b8ddeff4580f8f25
- Stage 2: 8d135b27382e53fa779297c1c99be64ee1a6ce28
- SEC-3 baseline: 5033c6f3066d959596cbc702d62ed6feb90b372e
- Candidate: e2ed18a7f07036e0ca1832d9b27b0126138d523a
- Go: 1.27.5 linux/amd64
- Inventory SHA-256: a7c84a08f90669fa91714031aaedf1ffb444d779d1b737d55ad9ffd4a59ddb93

## Runner guards

Use standard ubuntu-24.04 x64. Require 2 effective CPUs, 8 GiB total RAM,
6 GiB available RAM, 8 GiB free scratch and 100,000 free inodes. Scratch
must be ext4 or xfs. Three idle five-second intervals enforce CPU busy <=20%,
steal <=2%, I/O wait <=5%, full I/O pressure <=5%, and full memory pressure
<=1%. Compile-only verification and collection check the recorded mount ID,
device, target, filesystem and options. Both use a private temporary root on
that mount and pass it to Python and Go through TMPDIR, TMP, TEMP and GOTMPDIR.
Go build and module caches share a directory on the monitored scratch mount
across build phases, outside the evidence upload.
Evidence and collection paths must stay under the monitored root. The
supervisor aborts on a changed or nested mount, less than 1 GiB free scratch,
inode exhaustion, a cgroup OOM counter change, or the 270-minute deadline.

On failure or interruption the supervisor signals the collector group with
SIGTERM, allows up to ten seconds, then sends SIGKILL to a surviving group and
reaps the collector. It retains partial stdout and stderr and writes a failure
receipt if the evidence mount is still verifiable. Temporary scratch on the
disposable VM is left available for inspection. No sample is retried.
Guest checks are periodic. VM loss or a SIGKILL sent to the supervisor itself
can prevent cleanup or evidence publication.
The upload requires a sealed manifest and a recheck against the preflight mount.
The outer manifest covers the inner manifest. A missing preflight receipt, a
changed evidence mount or a nested mount prevents upload; job logs remain the
fallback for diagnosis in those cases.

## Method

The unchanged Stage 2 collector and evaluator own the 24-window schedule,
warm-up exclusion, 48 measured AB/BA pairs, all 60 metrics (28 allocation,
32 timing), 10,000 seeded whole-window bootstrap draws, and inclusive 10%
ceiling. JSON is written first and Markdown rendered from it. All outputs
remain shadow evidence, not production qualification. The checkpoint
benchmark validates read-only state and does not measure checkpoint file
publication, rename, or durable sync.

## Local tests

Run:
PYTHONPATH=deploy python3 -B -m unittest deploy/test_perf_gate_04_stage3_runner.py -v
PYTHONPATH=deploy python3 -B -m unittest discover -s deploy -p 'test_perf_shadow*.py' -v

Tests use synthetic fixtures and do not invoke planner or collector. No
campaign workflow is started during implementation.
