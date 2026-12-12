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
- `internal/credentialid/claude_identity_test.go::TestClaudeSameEmailDistinctAccounts`
- `internal/credentialid/claude_identity_test.go::TestClaudeIdentityIgnoresTheOrganization`
- `internal/accounts/claude_identity_regression_test.go::TestRepairFoldsClaudeRecordsFiledPerOrganizationShape`
- `internal/accounts/sync_test.go::TestAccountSyncMergesClaudeLoginCapturedInDifferentOrganizationShapes`
- `internal/credentialid/claude_identity_test.go::TestClaudeLegacyEmailOnlyDocument`
- `internal/accounts/claude_identity_regression_test.go::TestClaudeTokenRotationDoesNotDuplicate`
- `internal/accounts/claude_identity_regression_test.go::TestClaudeSwitchDoesNotInheritStaleIdentity`

Proved: `TestClaudeIdentityReadsOauthAccount` was RED before the
credentialid fix (the stable key was the bare email) and green after.

- `go test ./internal/credentialid/` — `TestClaudeIdentityReadsOauthAccount`
  in `internal/credentialid/claude_identity_test.go` was RED before the
  credentialid fix (stable was the bare email) and passes after;
  `TestClaudeSameEmailDistinctAccounts` and
  `TestClaudeLegacyEmailOnlyDocument` pin the multi-account split and
  the legacy bare-email key.
- `go test -run TestClaude ./internal/accounts/` —
  `TestClaudeTokenRotationDoesNotDuplicate` and
  `TestClaudeSwitchDoesNotInheritStaleIdentity` in
  `internal/accounts/claude_identity_regression_test.go` cover the full
  rotation and post-switch scenarios;
  `TestClaudeProfileEmailUpgradesUnnamedProfileWithoutHomeEnv` in
  the accounts store tests caught the active-marker guard
  regression during development (it initially rejected the very injection
  that names an unnamed active profile).
- `go test -race ./internal/accounts/ ./internal/credentialid/ ./internal/quota/`
  green; `internal/desktop` failures identical to the clean-HEAD baseline
  (pricing-dependent fixtures).

## Addendum 2026-12-13: the organization is not part of the Claude key

This supersedes the `email|org|account` key shape above; the oauthAccount
read itself stays. One account was listed twice under its email after a
sync — same email, same account UUID, and even the same organization.
The two records differed in where the organization was written, not in
its value: the copy this app enriched from `.claude.json` read
`oauthAccount.organizationUuid` and keyed `email|org|account`, while the
copy the other device captured straight from Claude Code keeps
`organizationUuid` inside `claudeAiOauth`, a field the key never read, and
keyed `email|account`. Neither key is a prefix of the other, so the sync
merge and the local fold both kept them as two accounts. A device with
another organization selected would have keyed a third shape. Tokens were
never in the key; per-device token differences only accompany the bug.

`credentialid.Of("claude")` and `Claims` now name an account
`email|account`. The organization is read nowhere: it is the workspace a
sign-in is used in, not who signed in — the same decision the Devin key
took the same day. Two accounts of one person are still told apart, by
the account UUID.

- Existing records need no migration. `repairLocked` already trusts the
  document over a stored key when the email agrees, so both copies
  re-read as one account on the next list and fold. The record filed as
  `email|org|account` keeps its own ID, and the fold tombstones it, so
  other devices retire that copy. The record filed as `email|account`
  has an ID identical to the key both copies now share, so no tombstone
  can or need exist for it.
- The fold runs in `repairLocked` on the first list, before reconcile
  binds the active record — `active` is in-memory only. Both devices
  therefore fold by recency toward the same survivor, and reconcile then
  refreshes that copy with the live sign-in and marks it active. Verified
  against a copy of a real store exhibiting the pair: one row after the
  first list, the live tokens present, the old-shape key retired.
- One person signed into two Claude organizations still occupies one row
  per account UUID, not per organization.

Proved: with the organization restored in the key,
`TestClaudeIdentityIgnoresTheOrganization` in
`internal/credentialid/claude_identity_test.go`,
`TestRepairFoldsClaudeRecordsFiledPerOrganizationShape` in
`internal/accounts/claude_identity_regression_test.go` and
`TestAccountSyncMergesClaudeLoginCapturedInDifferentOrganizationShapes` in
`internal/accounts/sync_test.go` all fail. `TestClaudeSameEmailDistinctOrganizations`
was renamed `TestClaudeSameEmailDistinctAccounts`: the account UUID, not
the organization, is what keeps two logins of one email apart.
