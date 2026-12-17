# Lessons: stop a stale node from overwriting stored changes

**Created**: 2026-12-18

- The upsert was not an accident: #1356 went back to it because an
  insert-only store is wedged by a change a failed write left past the
  head. Switching to insert alone would have traded silent corruption for a
  stuck document; the fix needs the cleanup and the reclaim with it.
- "Seq is free" has two meanings in this store. Presence-only changes take a
  seq but have no row, so the unique index cannot refuse a stale insert
  there. Only the compare-and-set catches it, so the cleanup must run on
  that path too, not only on duplicate-key errors.
- An ambiguous compare-and-set error must not trigger the cleanup: the
  update may have applied and made the changes part of the history.
- A test that reads back through the node that wrote can be fooled by that
  node's cache. The repro reads through a fresh client for the database's
  view and through the stale node for its cache, separately.
