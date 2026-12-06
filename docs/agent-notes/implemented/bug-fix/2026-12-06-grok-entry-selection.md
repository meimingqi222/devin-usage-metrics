# Agent Note: Grok auth.json entries are selected deterministically and only from x.ai

Status: implemented

## Problem

A real machine's `~/.grok/auth.json` carried a foreign `cursor::session`
object beside the genuine login — same `refresh_token` shape, but
`oidc_issuer: https://cursor.com` and a user_id that is not the person's
x.ai id. Every reader picked "the first entry with a refresh_token":

- `credentialid` iterated the Go map in random order, so the stable key of
  the same document flipped between the real account and the foreign one
  across processes;
- `quota.grokEntry` iterated sorted keys, and `cursor::session` sorts
  before `https://…`, so quota always read the foreign entry;
- `accounts.tokenPair` iterated randomly, so merge-time token comparison
  disagreed with both.

The visible result: a profile keyed `grok|user_01M10X…` labelled with the
person's email, quota failures, and the same account listed as if it were
two different people.

## Decision

`credentialid.GrokEntry` is the single selection implementation: sorted
iteration, and an entry counts only when the issuer is the x.ai host or its key is namespaced to the x.ai issuer (the
key prefix covers older writes that predate the issuer field).
`quota.grokEntry`, `accounts.tokenPair` and `accounts.accountDocument` all
delegate to it.

`repairLocked` heals the corrupted state: when a profile's stored stable
key disagrees with what its own document yields while the email agrees,
the document wins — the key never had evidence independent of that
document, so the mismatch can only come from a past mis-extraction. A
crossed copy cannot trip this because its email would be foreign too.

## Consequences

- Foreign session entries are never read, compared or switched as Grok
  credentials; writing them back is harmless because every reader ignores
  them.
- Corrupted profiles re-key in place on the next reconcile and fold into
  the correct copy of the same account; no manual cleanup needed.

## Verification

- `internal/credentialid/grok_entry_test.go::TestGrokEntryIgnoresForeignSessions`
- `internal/credentialid/grok_entry_test.go::TestGrokForeignOnlyDocumentIsAnonymous`
- `internal/credentialid/grok_entry_test.go::TestGrokEntryAcceptsNamespacedKeyWithoutIssuer`
- `internal/accounts/grok_entry_regression_test.go::TestGrokTokenPairReadsTheXAIEntry`
- `internal/accounts/grok_entry_regression_test.go::TestGrokRepairRekeysForeignStableIDs`

- `go test ./internal/credentialid/` —
  `TestGrokEntryIgnoresForeignSessions`,
  `TestGrokForeignOnlyDocumentIsAnonymous` and
  `TestGrokEntryAcceptsNamespacedKeyWithoutIssuer` in
  `internal/credentialid/grok_entry_test.go` pin the selection against
  the exact polluted document shape observed on the user's machine.
- `go test -run TestGrok ./internal/accounts/` —
  `TestGrokTokenPairReadsTheXAIEntry` and
  `TestGrokRepairRekeysForeignStableIDs` in
  `internal/accounts/grok_entry_regression_test.go` cover token
  comparison and the manifest self-heal.

Proved: with GrokEntry iterating the map without the issuer check,
TestGrokEntryIgnoresForeignSessions picks the foreign cursor entry and fails
on the identity assertion (stable key would be the foreign user id).

