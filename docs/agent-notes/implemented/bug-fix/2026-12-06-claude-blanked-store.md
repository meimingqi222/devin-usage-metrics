# Agent Note: Claude's blanked file store still binds its profile

Status: implemented

## Problem

Claude Code's Windows file store can blank both tokens after a failed
refresh (anthropics/claude-code#91571): `.credentials.json` survives with
empty `accessToken`/`refreshToken` strings, `expiresAt: 0`, and the
scopes/subscription skeleton of the login. Every fresh Claude Code
process then fails authentication until `/login` runs again.

For the roster this produced the reported duplicate: the blanked document
is not an account (`accountDocument` requires a token), so reconcile
skipped it entirely, the live row never bound the surviving profile, and
the same email rendered twice — once as the unmatched live row, once as
the saved profile — with a bare "missing access token" error that read as
this app's bug.

## Decision

`claudeBlankedDocument` recognizes the skeleton: both token keys present
as empty strings plus surviving login metadata. Presence matters — a
document merely missing the keys is something else, and /logout removes
the file rather than blanking it, so a real sign-out never matches.

When the live read is blanked, reconcile binds the surviving non-hidden
Claude profile (there is exactly one Claude login per machine, and the
skeleton even keeps the refresh-token expiry the profile was captured
with) without capturing anything: empty tokens must never overwrite the
last real sign-in. The quota layer reports the state as what it is — the
login was blanked after a failed refresh, sign in again — instead of
"missing access token", and the desktop renders that case as guidance in
the UI language.

## Consequences

- The duplicate row disappears without user action; re-login in Claude
  Code restores quota automatically since the saved copy still holds the
  pre-blank sign-in only for display, never written back over a fresh
  login.
- A user with no surviving profile sees no phantom account: nothing is
  created from a blanked store.

## Verification

- `internal/accounts/claude_blanked_regression_test.go::TestClaudeBlankedStoreBindsTheSurvivingProfile`
- `internal/accounts/claude_blanked_regression_test.go::TestClaudeBlankedStoreWithoutProfileCreatesNothing`
- `internal/accounts/claude_blanked_regression_test.go::TestClaudeBlankedRecognition`
- `go test -run TestClaudeBlanked ./internal/accounts/` —
  `TestClaudeBlankedStoreBindsTheSurvivingProfile` reproduces the exact
  blanked document shape observed on the user's machine (skeleton copied
  verbatim, tokens already empty) and asserts the binding plus the
  no-overwrite rule; `TestClaudeBlankedStoreWithoutProfileCreatesNothing`
  and `TestClaudeBlankedRecognition` pin the negative cases in
  `internal/accounts/claude_blanked_regression_test.go`.

Proved: with claudeBlankedDocument returning nil, the blanked skeleton is
captured as a new account and TestClaudeBlankedStoreBindsTheSurvivingProfile
fails on the binding assertion instead of keeping the existing profile.

