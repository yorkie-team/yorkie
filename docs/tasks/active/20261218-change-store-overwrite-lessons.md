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
- An age threshold is not a lease. The first reclaim compared the ObjectID
  time from the inserting node's clock with the reclaiming node's clock, and
  checked the head and deleted in two steps, so a stalled or skewed write
  could commit a seq whose change was just deleted. Safety has to come from a
  fence the committing compare-and-set checks; the age can only tune
  liveness.
- The fence alone is not enough either: delete only the `_id`s collected
  before the fence moved. A "delete everything past the head" after the
  fence also deletes a write that read the new fence and inserted since.
- Hooks between the insert and the compare-and-set, and between the reclaim
  delete and the retry, make the interleaving deterministic. A sleep-based
  race test would have passed most runs on the broken version.

## Self review

- Round 1 (independent review of b2f66baf): one blocking finding (the
  reclaim race above), fixed with the write fence. Medium: a refused change
  at a presence-only seq is visible until its delete and can be cached by a
  reader; not closable without a write per presence-only seq or per-change
  commit marker, so narrowed to a warning log and stated in the design doc.
  Low: `_id` time now comes from the node clock; documented in
  `actor-change-query.md`.
- Round 2 (CodeRabbit on #2464, 5 Minor, all accepted): rolling-upgrade
  caveat (old nodes upsert and skip the fence); cleanup stated as best
  effort in the interface contract; bounded, failure-aware waits in the
  reclaim race test; one document per abandoned-change subtest so `-run`
  on one works; the below-head warning counts only inserts that landed.
- Round 3 (deploy-risk read of #2464): three fixes in de9ec533. A
  presence-only push moved the head over a leftover past it and committed
  that leftover as history, so its client got it twice; such pushes now
  reclaim (head, new head] before the compare-and-set, one indexed range
  read. During a rolling deploy an older node's upsert keeps the `_id` of
  the row it overwrites, so a discard by `_id` alone deleted the older
  node's committed change; the discard now also matches server seq, actor
  and client seq, which leaves only the same change of the same client
  (a retry). The one-minute age threshold refused a client's own retry at
  a leftover's seq; with the fence carrying safety it was dropped.
- A deploy-risk read (rollout strategy, mixed versions, the hot path's
  round trips) found what two code reviews missed. Review the upgrade path
  against the old code, not only the new code against itself.
