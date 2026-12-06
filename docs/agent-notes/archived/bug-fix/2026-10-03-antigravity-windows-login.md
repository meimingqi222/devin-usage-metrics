# Agent Note: Query current Antigravity login on Windows

Status: implemented
Archived: 2026-12-06
Superseded-by: 2026-11-07-antigravity-windows-credential-manager.md
Partly-superseded-by: 2026-11-07-antigravity-windows-credential-manager.md

## Problem

The quota card failed with Antigravity OAuth client not found after the old .gemini/oauth_creds.json access token expired. Windows discovery used that file even though installed Antigravity held its current login in state.vscdb. OAuth client auto-discovery was implemented only on macOS.

## Decision

On Windows prefer the current Antigravity globalStorage state database when a valid OAuth token entry exists. Read the nested base64/protobuf token and its refresh token with bounds-checked decoding and open SQLite read-only. Use the database account email. Fall back to the existing file source if current state is unavailable. Extract the installed Windows language server's matching Google OAuth client pair through adjacent PE RIP-relative config references; avoid mixing the separate Cloud Auth client pair. Environment overrides retain priority. Existing 401 refresh logic uses that client and current refresh token. Never write refreshed tokens into Antigravity's database.

## Alternatives considered

Reusing the stale Gemini file repeatedly fails and may refer to a different login. Asking the user to set OAuth client environment variables shifts an application integration bug to the user. Blindly pairing strings from the executable mixes two distinct clients. Changing or overwriting the desktop app database is unnecessary.

## Consequences

Current Windows login can query quota even when the old file has expired. OAuth refresh is in memory for the current-state source. The installed default user-level Antigravity executable and its current Windows x64 config layout are required for automatic client discovery; unsupported layouts fail closed. macOS keychain consent behavior is unchanged.

## Superseded

"On Windows prefer the current Antigravity globalStorage state database"
no longer holds when the Credential Manager has Antigravity's item
(`gemini:antigravity`): Antigravity 2.x reads its sign-in there, so
discovery and switching use that item, and the state database is a mirror
and the fallback when the item is absent. The OAuth client discovery and
the read-only token parsing above still hold.

## Verification

- `internal/quota/quota_test.go::TestAntigravityStateTokenCarriesEmail`
- `internal/quota/quota_test.go::TestDiscoveryAndPrivateStore`
- `internal/quota/gaps_test.go::TestAntigravityStateReadOnly`
- `internal/accounts/login_test.go::TestAntigravityOAuthFlow`

The Rust Antigravity parser and live-quota tests were removed with the old tree; the Go contract lives in `internal/quota` and `internal/accounts`.

Proved: Temporarily dropping the parsed refresh token caused the bound token test to fail with empty refresh versus fake-refresh, then the change was reverted. Synthetic parser tests cover truncated state, invalid PE data and absent client references. On the user's actual installation, the current access token first returned 401; refresh and quota queries returned HTTP 200. The Rust live integration test then passed and returned nonempty quota windows without printing credentials or writing the login database.
