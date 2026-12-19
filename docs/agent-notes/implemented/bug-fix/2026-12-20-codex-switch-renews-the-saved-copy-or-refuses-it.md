# Agent Note: A Codex switch renews the saved copy or refuses it

Status: implemented

## Problem

Switching to a saved Codex account reported success and changed only this app's display.

A saved copy whose tokens ran out was written as it was. Codex's refresh tokens rotate: a copy that came from a backup or another device holds the token as it was when that copy was made, and the issuer refuses it once the live login refreshed elsewhere. The switch wrote the stale tokens into `auth.json`, read them back unchanged and said "Switched". Codex then held a sign-in it could not refresh. What a running Codex does with a switch is a separate decision, recorded in `2026-12-20-codex-switch-stops-what-codex-is-running-as.md`.

## Decision

- A Codex copy that Codex would refresh on loading is renewed before it reaches the live store. The rule is Codex's own (`proactive_refresh_reason` in its login crate): a JWT access token decides by its expiry, with a five-minute window; only a token without a parseable expiry falls back to `last_refresh` being eight days old. Anything else is written as it is, and no request is made.
- The renewal uses the copy's own refresh token and writes the rotated tokens back into the copy, through the path a quota refresh already uses. It takes the account's quota gate first (`lockAccount`), so a quota refresh and a switch renewal never send one refresh token twice: the issuer refuses the second as a reuse, and Codex signs out on that answer.
- A refusal the issuer makes permanent (HTTP 401, `invalid_grant`, `refresh_token_expired`, `refresh_token_reused`, `refresh_token_invalidated`) ends the switch before anything is written, with `ErrSignInExpired`. The record is flagged by the hash of the refresh token that was refused, is listed as not switchable until the copy changes, and is not asked about again meanwhile. A new sign-in, or any other change to the copy, clears the flag on the next look. Nothing is persisted.
- Any other renewal failure (an unreachable issuer, a 5xx, a rate limit) also fails the switch, since nobody can vouch for the tokens, but retires nothing.

## Alternatives considered

Refreshing on every switch. It rotates the refresh token for nothing, and cockpit-tools, which this follows, refreshes only when due.

Treating every failed renewal as an expired copy. A rate limit would retire a healthy copy until a restart.

## Consequences

A switch to a saved copy that ran out costs one issuer request and rotates that copy's tokens.

The expired flag lives in memory. After a restart the record reads as switchable until the next attempt, which refuses again without writing.

## Verification

- `internal/accounts/codex_switch_test.go::TestCodexSwitchRefusesExpiredCopy`
- `internal/accounts/codex_switch_test.go::TestCodexSwitchWritesRenewedCopy`
- `internal/accounts/codex_switch_test.go::TestCodexSwitchRenewalFailureLeavesCopySwitchable`
- `internal/accounts/codex_switch_test.go::TestExpiredCodexCopyRecoversWithANewSignIn`
- `internal/accounts/codex_switch_test.go::TestCodexSwitchLeavesFreshCopyAlone`
- `internal/quota/codex_switch_test.go::TestCodexSignInDueFollowsCodex`
- `internal/quota/codex_switch_test.go::TestPrepareCodexSwitchRefusesWhatTheIssuerRefuses`
- `internal/quota/codex_switch_test.go::TestIsSignInExpiredNamesOnlyRefusals`

Proved: with `prepareCodex` no longer called from `Store.SwitchContext`, `TestCodexSwitchRefusesExpiredCopy` fails with `switch to a copy the issuer refused: <nil>` (the copy is written and success reported, which is the original report), `TestCodexSwitchWritesRenewedCopy` with `the live store did not receive the renewed sign-in`, and `TestCodexSwitchRenewalFailureLeavesCopySwitchable` with `an unavailable issuer: <nil>`.
