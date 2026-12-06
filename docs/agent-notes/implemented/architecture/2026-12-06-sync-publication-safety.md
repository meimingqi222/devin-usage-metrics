# Agent Note: publish and GC only what the manifest graph can verify

Status: implemented

## Problem

Publishing and garbage collection each used to walk partial state. An
incomplete collection could publish a snapshot the client cannot rebuild, an
audited object could be rewritten from unverified data, and GC could skip an
unreadable root and then delete the blocks that root referenced. Each is a
data-loss or unrecoverable-state path, and each was fixed as its own incident.

## Decision

Three invariants, applied together:

- Reject an incomplete usage snapshot before taking the writer lock, so a
  failed source never writes an object or publishes a manifest.
- Repair audited objects only from verified local data, and export the audit
  before a no-op or a new manifest.
- GC completes root marking before any deletion and aborts on an unreadable
  head, missing manifest, hash mismatch, malformed JSON or invalid reference
  instead of skipping the bad root. Current, previous and recent upload
  manifests remain roots; retention and legacy migration stay in effect.

## Alternatives considered

Skipping only the bad root is unsafe: its block references are exactly what
is unknown. Disabling GC permanently would prevent quota recovery.

## Consequences

A corrupt tenant blocks its own cleanup until repaired, while other tenants
continue independently. A read error surfaces as a refused publish, not as a
snapshot that silently loses history.

## Verification

- `sync-server/main_test.go::TestGCStopsOnCorruptRoots`

The per-incident detail (audit export ordering, the exact collection errors)
is archived with the notes this one replaces.
