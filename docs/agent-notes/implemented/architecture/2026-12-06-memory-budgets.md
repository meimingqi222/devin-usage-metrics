# Agent Note: memory is bounded by named budgets, not by cache luck

Status: implemented

## Problem

The long-running tray process grew to roughly 500MB resident set: the decoded
JSONL cache, the remote caches and per-agent retained data each grew without a
ceiling, and a global GC left settled RSS at the load high-water mark.

## Decision

Every large cache has a named budget and an eviction rule:

- `decodedBudget` (16 MiB) bounds the decoded transcript cache, evicting least
  recently used entries; a single oversized source is dropped alone rather
  than flushing useful history (`internal/data/files.go`).
- Devin `message_nodes` and SQL-agent rows are streamed through
  `sqlite.DB.EachBorrowedText` instead of being collected first, so the
  importer never holds a whole conversation.
- `trayMemoryLimit` (192 MiB) plus `SetGCPercent(30)` after each job and
  `FreeOSMemory` on tray-only runs make resident memory track the live set.
- Visited agents' data is dropped once the user moved on; only counts and
  compact turn rows stay.

## Alternatives considered

Caching everything forever produced the 500MB set. Shrinking caches while
keeping a global GC left RSS at the high-water mark. Keeping a
`map[Agent]Data` retained 5-40MB per agent the sidebar and tray never needed.

## Consequences

Steady resident memory is ~100-150MB (a live tray measured ~156MB physical
footprint). The cost is bounded CPU on cache misses: re-decoding the largest
agents costs ~200-400ms. Loosening any budget value re-inflates RSS.

## Verification

- `internal/data/files_internal_test.go::TestDecodedCacheKeepsRecentlyReadHistory`
- `internal/data/files_internal_test.go::TestOversizedDecodedFileDoesNotFlushCache`
- `internal/desktop/tray_test.go::TestTrayOverviewIndependentOfDashboardAndRemote`

Proved: removing the eviction fails the recency test on `cache weight …
exceeds budget`; allowing an oversized file past the budget fails the second
test instead of dropping that one file.
