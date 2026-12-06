# Agent Note: an Antigravity switch writes the system store and every mirror

Status: implemented

## Problem

Antigravity 2.x and its `agy` language service treat the system credential
store as authoritative while the client also restores a session from a state
database and file mirrors. Writing only one of them produced the upstream
"switch looks successful but stays on the old account" failure, and two
records could end up claiming the same login.

## Decision

- The switch writes the system credential store (`gemini` service; Windows
  Credential Manager, macOS keychain, Linux Secret Service) before and after
  stopping the language service, then re-asserts the target through
  `Reapply` once the supervisor respawns the child.
- Every mirror the client restores from is refreshed: the state database, the
  `~/.gemini` file trio and the active-account record.
- A live client is hot-switched by killing only its language service; a full
  restart remains the fallback and only then sweeps orphan services.
- Which record owns an account is decided by the issuer, not by a record's
  stamped name: Google names a claims-less access token, and a copy whose
  tokens belong to another account is retired rather than switched to.
- Every switch write passes the target checks, and network lookups run outside
  the store lock so the UI thread never blocks on Google.

## Alternatives considered

Writing only the keychain leaves the file mirrors pointing at the previous
account on the next launch. Trusting the stamped record name keeps a crossed
copy switchable and answers quota for the wrong account. Holding the store
lock across the issuer lookup freezes the UI for the length of a network
round-trip.

## Consequences

A switch touches several stores, so a partial failure is reported as partial
state rather than rolled back; the keychain remains the truth source the
client re-reads. A client that refuses to quit fails the switch before any
write.

## Verification

- `internal/accounts/accounts_test.go::TestSwitchRejectsContaminatedCopy`
- `internal/accounts/switch_safety_test.go::TestIdentityLookupsRunOutsideTheStoreLock`

The per-incident detail (Credential Manager parsing, claims-less naming,
target checks) is archived with the notes this one replaces.
