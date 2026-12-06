# Agent Note: a sync fails on its own leftovers only when it cannot set them aside

Status: implemented

## Problem

Account sync reported "A saved account file conflicts with the incoming
change. Restart the app and sync again." — advice that can never work, because
the condition is deterministic: `ApplySync` filed an incoming entry under the
profile ID it derives from the entry's identity, found a credential file
already at that path, and refused. Two ways to reach it:

- A leftover file from an interrupted import or apply whose profile never
  reached the manifest. Its rollback removes files it created, but anything
  written before a crash stays.
- A saved copy whose identity fields an agent blanked (Claude does on sign
  out), so the profile no longer produces the sync key the entry is filed
  under, and the entry looks new even though the profile ID matches.

## Decision

- An incoming entry that derives an existing profile's ID is adopted into that
  profile (`byID` lookup) instead of being treated as a new account: same
  record, seen through a copy that lost its claim.
- A file at the incoming entry's path that no profile claims is moved aside as
  `<path>.orphan-<UTC timestamp>` and the entry takes the ID. `ErrBackupFileConflict`
  now means only "the leftover could not be moved", which is a filesystem
  problem the user can act on, not a sync state.

## Alternatives considered

Keeping the hard conflict and improving the message: the user still cannot
resolve it, because nothing in the UI shows or removes the stray file.
Deleting the leftover outright: it may be the only copy of a sign-in whose
profile is gone, so it is preserved rather than discarded.

## Consequences

A stale file no longer blocks account sync, and the orphaned bytes are still on
disk for recovery (the store never reads `.orphan-*`). The adoption path is
defensive: with the email a profile keeps in its own metadata, a blanked copy
usually still derives its key, so the orphan case is the reachable one.

## Verification

- `internal/accounts/sync_test.go::TestAccountSyncTakesOverAnOrphanFile`
- `internal/accounts/sync_test.go::TestAccountSyncAdoptsClaimlessCopyOfTheSameRecord`

Proved: with `ApplySync` restored to the plain existence check, the orphan test
fails with the user's exact error (`account backup conflicts with an existing
saved file`); with the fix both pass.
