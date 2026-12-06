# Agent Note: Claude identity lives in oauthAccount, not claudeAiOauth

Status: implemented

## Problem

The quota roster rendered one Claude login as two rows with the same
email — one bound active, one failing quota lookup. Two compounding
defects caused it.

First, `credentialid` read the organization and account keys only from
`claudeAiOauth` and the document root, where real Claude documents never
put them: `.claude.json` keeps them inside `oauthAccount`. Every capture
therefore keyed on the bare email. Email-only rotated documents could not
merge back into their profile cleanly, and two organizations of one
person collapsed onto a single stable key.

Second, once captures were enriched from `.claude.json`, the staleness
guard trusted that file over the strongest witness available: switching
Claude in this app rewrites `.credentials.json` without touching
`.claude.json`, so right after a switch the file names the previous
account by construction. Grafting that identity onto the switched login's
tokens made two profiles claim-compatible on one stable key, both ended
active, and the roster rendered the same address twice.

## Decision

In `internal/credentialid`: Claude identity (emailAddress, accountUuid,
organizationUuid) is read from the `oauthAccount` object with
`claudeAiOauth` and flat document fields as legacy fallbacks, in both
`Of` and `Claims` so add-time keys and merge-time comparisons agree.

In `internal/accounts`: captures and post-login copies are enriched with
a trimmed oauthAccount — identity fields only, since billing flags,
rate-limit tiers and fetch timestamps would churn docHash on every agent
refresh. `claudeEmailAcceptableLocked` rejects the file's identity
whenever the profile this app switched in still holds the live tokens and
its email differs; an unnamed active profile does not trigger the
rejection, because naming it is the injection's whole purpose.

## Consequences

- Existing profiles keyed on the bare email upgrade in place to
  `email|org|account` through the prefix-merge rule; no migration or user
  action needed.
- One person signed into two Claude organizations now occupies two rows
  instead of collapsing into one.
- A credential document may carry a trimmed oauthAccount; backup/sync
  consumers must treat it as identity metadata, never as proof of
  freshness.

## Verification

- `internal/credentialid/claude_identity_test.go::TestClaudeIdentityReadsOauthAccount`
- `internal/credentialid/claude_identity_test.go::TestClaudeSameEmailDistinctOrganizations`
- `internal/credentialid/claude_identity_test.go::TestClaudeLegacyEmailOnlyDocument`
- `internal/accounts/claude_identity_regression_test.go::TestClaudeTokenRotationDoesNotDuplicate`
- `internal/accounts/claude_identity_regression_test.go::TestClaudeSwitchDoesNotInheritStaleIdentity`

Proved: `TestClaudeIdentityReadsOauthAccount` was RED before the
credentialid fix (the stable key was the bare email) and green after.

- `go test ./internal/credentialid/` — `TestClaudeIdentityReadsOauthAccount`
  in `internal/credentialid/claude_identity_test.go` was RED before the
  credentialid fix (stable was the bare email) and passes after;
  `TestClaudeSameEmailDistinctOrganizations` and
  `TestClaudeLegacyEmailOnlyDocument` pin the multi-organization split and
  the legacy bare-email key.
- `go test -run TestClaude ./internal/accounts/` —
  `TestClaudeTokenRotationDoesNotDuplicate` and
  `TestClaudeSwitchDoesNotInheritStaleIdentity` in
  `internal/accounts/claude_identity_regression_test.go` cover the full
  rotation and post-switch scenarios;
  `TestClaudeProfileEmailUpgradesUnnamedProfileWithoutHomeEnv` in
  `internal/accounts/accounts_test.go` caught the active-marker guard
  regression during development (it initially rejected the very injection
  that names an unnamed active profile).
- `go test -race ./internal/accounts/ ./internal/credentialid/ ./internal/quota/`
  green; `internal/desktop` failures identical to the clean-HEAD baseline
  (pricing-dependent fixtures).
