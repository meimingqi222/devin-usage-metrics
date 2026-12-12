# Agent Note: Devin CLI logins are exact, and an organization is not an account

Status: implemented

## Problem

The profile store's matching rules assume an agent client can write a stale sign-in back while it shuts down: an unidentified live login is filed under the active profile and keeps its attribution. They also read a Devin document's org ID as its identity. Both are wrong for the Devin CLI. Its files change only when the user signs in or this app switches, and every member of an organization shares its org ID. Two accounts in one organization therefore filed under a single record: adding the second overwrote the first account's saved login, and after switching to a named one the refresh moved "in use" back to its neighbor.

## Decision

- `exactLive` in `internal/accounts/accounts.go` marks Devin as a store with no stale writes. Reconcile captures a token no saved copy holds as an account of its own and makes it the one in use; `upsertLocked` merges nothing into the active record on attribution alone.
- The CLI's files hold only the sign-in, yet every refresh and switch files the document it reads back into the saved copy. `withSavedNaming` puts the account's naming fields back first. Left as read, a named account's copy lost what names it, no longer matched its own record, and the next switch to it was refused as a different account.
- `credentialid.Of("devin")` names an account `email|account`; the org ID is no part of it (see the 2026-12-13 addendum). Email comes first so that the email alone, which is all a CLI read-back can be named by, is a prefix of an import's richer key: the store's existing "same account, named more precisely" relation.
- Only a document holding an API/session token and an organization ID is a Devin account (`quota.DevinCLIAccount`). The legacy web-cookie records stay quota cards and never enter the store.
- A switch edits one top-level key in `credentials.toml` (a missing key joins the top-level table, never the last `[table]`) and `devin.org_id` in `config.json`, keeping every other setting. A failed config write puts the previous login back and leaves no credentials file where there was none.
- Token/JSON import accepts cockpit-tools Windsurf account exports. A pasted `devin-session-token$` that carries no email is named by Devin (`GetCurrentUserName`) on a best effort; other token kinds are not asked about.

## Alternatives considered

Keeping the org ID as the identity and relaxing the same-token merge for Devin only passes the two-organization case. One organization with several members is the usual reason to switch at all.

Reusing the Antigravity rules unchanged, including "an unprovable login keeps the previous attribution" (`bug-fix/2026-11-07-antigravity-claims-less-attribution.md`), is kept for every other provider: their clients do write stale sign-ins back. Devin is the one store known not to, so it is the one exception rather than a reason to relax the rule for all.

## Consequences

Two unnamed Devin accounts are told apart by their token, so signing in again to the same account through the CLI adds a second "Devin (id)" row instead of merging. Nothing is lost that way. Unnamed accounts do not sync, as for every credential without a stable claim. `config.json` is rewritten with two-space indentation: values are kept, formatting is not.

## Verification

- `internal/accounts/devin_heal_test.go::TestHealDevinIdentitiesBackfillsEmail`
- `internal/accounts/devin_heal_test.go::TestHealDevinIdentitiesKeepsRejectedTokens`
- `internal/accounts/devin_test.go::TestDevinSameOrgAccountsStayDistinct`
- `internal/accounts/devin_test.go::TestDevinSameOrgAccountsStayDistinct`
- `internal/accounts/devin_test.go::TestDevinExternalLoginBecomesItsOwnAccount`
- `internal/accounts/devin_test.go::TestDevinNamedAccountSurvivesSwitchingAwayAndBack`
- `internal/accounts/devin_test.go::TestDevinCookieRecordStaysQuotaOnly`
- `internal/accounts/devin_test.go::TestDevinCaptureAddAndSwitch`
- `internal/accounts/devin_test.go::TestResolveDevinIdentities`
- `internal/accounts/devin_test.go::TestDevinNamedAccountSyncsAndSwitchesElsewhere`
- `internal/quota/devin_test.go::TestWriteDevinCLIEditsOnlyTheSignIn`
- `internal/quota/devin_test.go::TestWriteDevinCLIFailureLeavesTheLoginUntouched`
- `internal/desktop/accounts_test.go::TestDevinAccountManagerImport`

Proved: with the org ID as identity, `TestDevinSameOrgAccountsStayDistinct` fails (`two accounts in one organization became one`), `TestDevinNamedAccountStaysActiveAfterSwitch` fails (`wrong account in use`) and `TestDevinCookieRecordStaysQuotaOnly` fails at `Add` (`a cookie record was saved as a switchable account`). Without `withSavedNaming`, `TestDevinNamedAccountSurvivesSwitchingAwayAndBack` fails at the switch back (`the saved sign-in belongs to a different account; sign in again`).

## Desktop IDE switching (addendum, same day)

The CLI is only one of the two sign-in stores. The desktop IDE — a VS Code fork — keeps its login in `User/globalStorage/state.vscdb` under the user-data directory (`%APPDATA%\Devin` on Windows), split between a plaintext `windsurfAuthStatus` row and safeStorage-encrypted session secrets. cockpit-tools switches that store, not the CLI; one Devin switch now writes both for one logical account.

- The IDE's local session credential is the session token (`devin-session-token$…`), not the machine-bound, short-lived `ide_token`. cockpit-tools refreshed away from injecting `ide_token`: its auth1 preflight updates the account, then writes the session token as `apiKey`/`accessToken`. The Go switch follows that shape. Session-token and authorization-code imports therefore switch the desktop too instead of being CLI-only.
- auth1 accounts still run the preflight chain (`WindsurfPostAuth` → `GetOneTimeAuthToken` → `RegisterUser` → `GetCurrentUser`) to renew the session token before writing. If the chain fails but the copy already holds a session token, the switch degrades to that token; only an auth1-only copy with nothing to fall back on stops before touching either store.
- The CLI write is primary; an IDE failure after it is reported as partial state, never rolled back. The IDE is restarted only if it was running.
- safeStorage: Windows AES-256-GCM with the DPAPI-protected key from `Local State`; macOS AES-128-CBC/PBKDF2-SHA1(1003) from the login keychain; Linux the hardcoded v10 key (v11 Secret Service is reported unsupported rather than written wrong). `codeium.installationId` is preserved across injections — replacing it makes every switch a new-machine login the server rejects.
- `windsurfAuthStatus` writes `apiKey`, `name`, `apiServerUrl`, `status`, `user`, and `timestamp` for every account. `sessionToken`, `authMethod:"auth1"`, `accountId`, `primaryOrgId`, and the UserStatus protobuf are written when the access token starts with `devin-session-token$` — including session-token imports without auth1 — matching cockpit-tools' token check.
- `windsurf.pendingApiKeyMigration` is written only for tokens the client can migrate (`sk-ws-01-`, `devin-session-token$`, `cog_`); other tokens remove a stale marker.
- The running IDE holds the state in memory and writes it back on shutdown, so it is closed before the injection and only restarted when it had been open.
- Capturing the IDE's live login into the account list is deliberately absent: it usually duplicates the CLI login, and a capture with no stable subject would add a row the user cannot attribute.

## Verification (IDE half)

- `internal/accounts/devin_ide_test.go::TestDevinIDEAccountSwitchesBothStores`
- `internal/accounts/devin_ide_test.go::TestDevinSessionAccountSwitchesBothStores`
- `internal/accounts/devin_ide_test.go::TestDevinSwitchCreatesCLIWithoutLiveLogin`
- `internal/accounts/devin_ide_test.go::TestDevinRefreshFailureFallsBackToSavedToken`
- `internal/accounts/devin_ide_test.go::TestDevinIDEInjectionFailureKeepsTheCLISwitch`
- `internal/accounts/devin_ide_test.go::TestDevinSwitchCreatesCLIWithoutLiveLogin`
- `internal/accounts/devin_auth1_test.go::TestRefreshDevinIDERunsTheChain`
- `internal/accounts/devin_auth1_test.go::TestEnrichDevinAuth1ExpandsBareAuth1`
- `internal/devinide/inject_test.go::TestInjectWritesTheIDELayout`
- `internal/devinide/inject_test.go::TestInjectAPIKeyAccountUsesLegacyStatusShape`
- `internal/devinide/inject_test.go::TestInjectUnsupportedTokenClearsPendingMigration`
- `internal/devinide/inject_test.go::TestInjectKeepsTheInstallationID`
- `internal/devinide/inject_test.go::TestCryptoRoundTrip`
- `internal/desktop/accounts_test.go::TestDevinSwitchWithoutLiveCLIAccount`

## Addendum 2026-12-06: identity comes from the UserStatus protobuf

An imported auth1-only account initially displayed as its raw
`org-…|account-…` stable key because the document never gained an email.
Two protocol details were wrong:

- `GetCurrentUser` must be asked with the **session token**, not the
  machine-bound ide_token — the ide_token can be scoped to messaging only.
  cockpit-tools' working client (`windsurf_devin_oauth.rs`) verifies this.
- The response protobuf itself carries the display identity: field 3 is
  the name, field 7 the email (the layout cockpit-tools' frontend parses
  in `parseWindsurfProtoSummary`). `parseUserStatusIdentity` lifts them
  into the refresh result, and `EnrichDevinAuth1` stamps them onto the
  document before falling back to the separate GetCurrentUserName RPC.

Regression: `TestEnrichDevinAuth1TakesIdentityFromUserStatus` (asserts the
session token is what GetCurrentUser is asked with, and that email/name
land in the document) and `TestParseUserStatusIdentity` in
`internal/accounts/devin_auth1_test.go`.

Correction to the field layout above: the first mapping (outer fields 3/7,
copied from cockpit-tools' frontend parser) was wrong for what the service
actually sends — it stamped synthetic key material into the email slot of
real accounts. Measured against the live service the response nests the
user message in outer field 1, with the name at inner field 2 and the
email at inner field 3. `parseUserStatusIdentity` follows the measured
layout, `devinEmailPlausible`/`devinNamePlausible` reject corruption shapes
($, whitespace, control bytes) so a wrong read can never stamp again, and
`HealDevinIdentities` overwrites already-corrupted identity rather than
skipping it. Regression: `TestHealDevinIdentitiesRepairsCorruptedEmail`
and `TestDevinIdentityPlausibility` in
`internal/accounts/devin_heal_test.go`.

Accounts imported before this fix keep their raw-key label until re-added;
the stable key does not change, so a re-import merges in place rather than
duplicating.

## Addendum 2026-12-06b: session-token identity resolution and healing

Two more truths measured against the live service:

- `GetCurrentUserName` (the JSON RPC used at import time) only ever
  returns `name` + `userId`, **never the email** — that is why
  authorization-code imports displayed as the raw `org|account` key.
- `GetCurrentUser` (protobuf) answers the full display identity for a
  **bare session token** with only `x-auth-token`/`x-devin-session-token`
  headers — no account/org headers needed. Field 3 is the name, field 7
  the email.

`devinSessionIdentity` therefore runs the protobuf exchange first and
falls back to the JSON RPC. Because imported documents already hold the
session token, `Store.HealDevinIdentities` repairs existing unnamed
profiles in place (email/name only; tokens and stable keys are never
touched), wired into the desktop quota worker after each reconcile so
accounts heal without re-importing.

Regression: `TestHealDevinIdentitiesBackfillsEmail`,
`TestHealDevinIdentitiesKeepsRejectedTokens` in
`internal/accounts/devin_heal_test.go`.

## Addendum 2026-12-06c: the UI actually reaches the two-store switch

The IDE code existed but the desktop switch worker routed only
`antigravity` to `SwitchApp`; Devin called `Store.Switch` directly and only
ever wrote the CLI. Two more gates made the button ineffective:

- `startSwitch` required a discovered live CLI account. Devin's CLI files
  are writable even when empty, so the UI now falls back to
  `quota.DevinCLIStoreAccount()` and `Switch` permits a missing prior
  document. The first login is created by the switch instead of showing
  "sign in to this agent first".
- The IDE half required auth1. It now runs for any account with a session
  token; auth1 only adds the preflight refresh.

`switchAccountNow` routes Devin through `SwitchApp`, and both stores are
written before the UI reports success. The explicit Devin button confirms
first because a running IDE is closed and reopened.

Regression: `TestDevinSwitchWithoutLiveCLIAccount` in
`internal/desktop/accounts_test.go` (no live CLI account, switch still
creates the CLI files), plus the IDE-half tests above.

## Addendum 2026-12-06d: the secret row is a Node Buffer, not a base64 string

A switch reported success and the IDE still opened on "sign in": the two
`windsurf_auth.sessions` rows it wrote were unreadable to the client. The
row value is `{"type":"Buffer","data":…}` where `data` must be the byte
**array** `Buffer.prototype.toJSON` produces — `Buffer.from(value.data)`
is handed straight to safeStorage. `json.Marshal` encodes a `[]byte` as a
base64 string, so the row carried the ciphertext as text in `data`, the
client's `Buffer.from` read those characters as UTF-8, the decrypt failed, the
extension found no session (`windsurf-auth`'s `getSecret` swallows the
error and returns `[]`) and its logged-out path ran: `windsurfAuthStatus`
was set to `null` and the secret rows were dropped. Measured on a live
install: our row held `"data":"<base64>"`, the client's own rows hold
`"data":[118,49,48,…]` (the bytes of the `v10` prefix as numbers), and the
Devin ACP log went from `awaiting auth` / `timed out waiting for auth state`
to `Authenticated bundled agent with Devin API key` once the encoding was
fixed.

`encodeBuffer` now writes the byte array; `decodeBuffer` still accepts
both shapes so a row written by the broken build can be captured. The
existing round-trip test could not see this: `decodeBuffer` understood
our own base64 rows.

Regression: `TestInjectStoresSecretsAsNodeBufferArrays` (asserts the
stored `data` is a byte array that decrypts) and
`TestDecodeBufferAcceptsClientAndLegacyRows` in
`internal/devinide/inject_test.go`. Proved: with the base64 encoding
restored the first fails with `data is not a byte array, so the client
cannot decode it`.

## Addendum 2026-12-13: the organization is not part of the Devin key

This supersedes the `email|org|account` rule above. One account was
listed twice under its email after a sync, and stayed twice on every
device. The two records carried different session tokens, which looked
like a token-keyed identity, but tokens were never in the key: the
records differed in `org_id`. Each device's CLI keeps `devin.org_id` as
a setting, whichever organization that device had selected, so the same
login was captured as `email|org-a` on one device and `email|org-b` on
another. Neither key is a prefix of the other, so the sync merge and
the local fold both kept them as two accounts. Signing in again on one
device reproduced it without sync: the fresh login is captured unnamed,
the heal names it by email, and it lands beside the older record under
the other organization.

`credentialid.Of("devin")` now names an account `email|account`. The
organization is still read and written (`quota.DevinCLIAccount`, every
switch), as the workspace the sign-in is used with, not as who signed
in.

- Existing records need no migration. `repairLocked` already trusts the
  document over a stored key when the email agrees, so both copies
  re-read as one account on the next list and fold. The fold tombstones
  only what the survivor does not claim, chiefly the dropped record's
  own ID, so other devices retire that copy as with any fold.
- A record's organization now follows the most recent sign-in: a
  capture whose tokens match the saved copy takes the CLI's current
  `org_id`, and a fresh login replaces the older record.

Rejected: keying sync by the email for Devin only, as Antigravity does,
while leaving `email|org|account` as the StableID. It merges the sync
entries, but the live capture still files a second record whenever the
CLI's organization differs from the saved one, for repair to fold again
on every refresh.

Regression: `TestDevinIdentityIgnoresTheOrganization` in
`internal/credentialid/devin_identity_test.go`;
`TestAccountSyncMergesDevinLoginCapturedInDifferentOrganizations` in
`internal/accounts/sync_test.go`;
`TestRepairFoldsDevinRecordsFiledPerOrganization` and
`TestDevinFreshSignInToASavedAccountFoldsAfterHealing` in
`internal/accounts/devin_test.go`. Proved: with `email|org|account`
restored all four fail, the identity test with
`one account keyed differently per organization: "user@example.test|org-a" vs "user@example.test|org-b"`.
