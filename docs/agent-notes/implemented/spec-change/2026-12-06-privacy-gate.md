# Agent Note: a privacy gate before history, not after

Status: implemented

## Problem

Personal data had reached published history: two agent notes carried a real
e-mail address, two test fixtures were named after the owner's accounts, three
notes and two Rust sources quoted real home directories, and commit metadata
carried a personal QQ address, a machine hostname and a `Co-Authored-By`
trailer with a real name and address. None of it was a credential, so no
review looked for it, and once pushed it survives in every clone, in tags and
in GitHub's pull-request refs. Removing it meant rewriting 199 commits.

## Decision

`scripts/privacy_scan.py` is the single gate, run in two places:

- `.githooks/pre-commit` scans what the commit would add (`--staged`) and the
  identity the commit will carry (`user.name` / `user.email`), so a value is
  refused before it enters history. Installed per clone with
  `python scripts/privacy_scan.py --install` (sets `core.hooksPath`).
- The CI `privacy` job runs `--history` on a full clone: every blob reachable
  from a ref, every commit message and every author/committer identity.

Rules cover private addresses, session/`auth1`/Windsurf/GitHub/AWS tokens,
PEM private keys, common provider API keys (OpenAI, Google, Slack, Stripe)
and JWTs, home directories and Devin account identifiers. `scripts/privacy_allowlist.txt`
is the reviewed exception list (`file:`, `domain:`, `email:`, `home:`,
`text:`); findings print masked, so a CI log never republishes the value it
complains about. The token rule for session tokens needs 32 characters of
payload: real ones are hundreds, and the fixtures in this repository name
themselves (`devin-session-token$rejected`) so they stay under it.

## Alternatives considered

A Go package with a `go test` gate was written first and dropped: the same
check is 200 lines of Python, needs no build step, and the repository already
ships Python tooling (`scripts/package-release.py`, `tests/*.py`).

CI-only was rejected as the sole gate: it fails after the push, and the
history then has to be rewritten. The hook is the part that prevents.

Scanning author identities is deliberate. A commit message can be scrubbed
later, but a personal address in `%ae` is part of every commit object, and a
history rewrite is the only fix — so the hook checks the configured identity
before the commit object exists, not after it is pushed.

## Consequences

The hook is per clone and bypassable with `--no-verify`; CI remains the
backstop. The allowlist needs a reviewer: every line is a promise that the
value is not personal, so a careless `text:` entry silently disables a rule
for that exact value. Binary blobs are skipped (no personal data is expected
there, and a false positive would be unreadable).

## Verification

- `python scripts/privacy_scan.py --history` — clean on the rewritten history
  and fails on the pre-rewrite one (17 identity/message findings plus the
  tree findings).
- `tests/test_privacy_scan.py` — `RepositoryIsClean::test_working_tree` plus
  one case per rule and per allowlisted value.
