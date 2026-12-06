# Agent Note: one account must have one profile ID, and a binary field is not an identity

Status: implemented

## Problem

Two Devin accounts were listed twice in the Accounts page, both marked in use,
and a third row carried raw UserStatus protobuf bytes as its email. The store
held two records with the same profile ID, plus a record whose identity was
binary noise, and account sync was rewriting the store on every retry.

Three defects met:

- `credentialid.Of("devin")` trusted `doc["email"]` verbatim, so a document
  that once had protobuf bytes stamped into its email slot produced an identity
  (and label) of binary noise.
- `ApplySync` filed an incoming entry under the ID it derives without checking
  whether a record with that ID already existed. When the existing record's own
  copy was unreadable (or a takeover had moved it aside), the entry became a
  second record under the same ID: the list showed one account twice and one
  row hid the other.
- The orphan takeover from the previous fix ran before that check, so a live
  record's file could be set aside, making the next sync duplicate the ID and
  the one after that orphan again — the observed two-minute loop.

## Decision

- `credentialid.PlausibleEmail` drops an address that cannot be one (no single
  `@`, empty local part, no dot in the domain, whitespace/control bytes, `$`).
  Devin identity and label use it, so a corrupted email falls back to the
  org|account key instead of naming an account with noise.
- `Syncable` and `ApplySync` skip entries whose email field is present but
  implausible: such a document cannot name an account, and publishing it
  spreads the noise to every device and re-creates it on each retry.
- `ApplySync` adopts an incoming entry into an existing record when it derives
  that record's ID (including when the record's copy is unreadable), and only
  takes over an unclaimed file after that check, so a live record's file is
  never moved aside.
- `repairLocked` ends with `dedupeProfilesLocked`: records sharing a provider
  and ID collapse to the one with a readable copy, a named identity, then the
  newer edit.

## Alternatives considered

Deleting the leftover file outright instead of taking it over: it may be the
only copy of a sign-in whose record is gone. Dropping the whole corrupted
entry (no fallback identity): a claims-less cockpit export is legitimate and
must still sync, so the check is "present but implausible", not "absent".

## Consequences

A corrupted entry no longer creates a record, and an existing duplicate ID heals
on the next load instead of needing a manual edit. The loop stops after one
sync instead of repeating every cycle. A record whose email was corrupted keeps
its org|account identity until the healing pass fills the real address in.

## Verification

- `internal/credentialid/devin_identity_test.go::TestDevinIdentityIgnoresProtobufNoiseInEmail`
- `internal/accounts/sync_test.go::TestAccountSyncIgnoresAnEntryWhoseIdentityIsBinaryNoise`
- `internal/accounts/sync_test.go::TestAccountSyncRestoresAnUnreadableRecordInsteadOfDuplicatingIt`
- `internal/accounts/sync_test.go::TestAccountSyncTakesOverAnOrphanFile`

Proved: with ApplySync restored to the plain existence check, TestAccountSyncTakesOverAnOrphanFile fails with the reported message (ccount backup conflicts with an existing saved file); with the fix the same test passes and the orphan is kept as <path>.orphan-<UTC>.

