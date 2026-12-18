# Cover a loaded snapshot's content in its version vector

**Created**: 2026-12-18

## Problem

`CreateSnapshotInfo` stores an empty version vector when `versionvectors` has
no row for the document. That was meant for opt-out-only documents, but it is
also the state of every document nobody is attached to. Loading such a row
passed the empty vector on: a client that attached from it after a cache miss
got a vector without the authors of the older text, so its Text and Tree
deletions of that text were no-ops on every other replica (the editor saw `B`,
everyone else `BAAAA`). Rows built on an empty row kept the gap.

## Plan

- [x] Reproduce at Go level: `test/integration/snapshot_vector_test.go`
      (Go clients, MongoDB) and `server/packs/snapshot_vector_test.go`
      (memory backend, real empty row). Both fail on main.
- [x] DB-layer case for both drivers in `RunFindClosestSnapshotInfoTest`:
      the row stays empty without a versionvectors row, and loading it
      gives a vector covering the writer.
- [x] Raise a loaded snapshot's vector to the tickets it holds
      (`converter.BytesToSnapshotWithVector`, used by
      `NewInternalDocumentFromSnapshot`). This also repairs rows already
      stored, and rows built on them.
- [x] Audit readers of a stored row's vector: only `BuildUncollectedDoc` and
      `storeSnapshot` read it, both through `NewInternalDocumentFromSnapshot`;
      `pullSnapshot`, `BuildDocForCheckpoint`, compaction, revisions,
      `GetSnapshotMeta` and the cluster server build on those; the size
      gate reads `LiveSize` only.
- [x] Review round 1 (M1): an earlier commit stored `doc.VersionVector()`
      unconditionally. Reverted: it brought back unbounded per-actor
      vectors next to an inline body of up to 12 MB in opt-out, high-fan-out
      rows, and the read repair alone makes the empty row safe.
- [x] Update `docs/design/disable-gc-on-attach.md` and
      `docs/design/garbage-collection.md`.
- [x] `make verify`; integration tests for database, packs and
      `./test/integration/...`.

## Known limitations and follow-ups

- A document nobody is attached to is now collected with a full vector in
  `collectForCache`, opt-out `pullSnapshot` and `BuildDocForCheckpoint`
  (before, the empty vector collected nothing after a cache miss). Same
  class as offline-resumable-attach Tier 2; the server recovers through the
  rebuild of #2443.

- A `disableGC` client receives `{own actor: max lamport}` with a snapshot,
  so its own Text/Tree/Array deletions have the same gap. The contract
  forbids those operations on an opt-out attachment; an SDK guard would
  enforce it.
- The ticket walk costs about half of a snapshot decode on each load from a
  stored row. If it shows up in profiles, skip it only for rows shown to
  cover their snapshot, for example a flag set when the stored vector already
  held every ticket. The server version is not enough: a fixed server still
  stores an empty vector when no client has a versionvectors row.
