# Server writes: duplicate tickets and a GC-pinning version vector

**Created**: 2026-12-18

Design: `docs/design/server-writes.md`.

## Problem

1. `documents.UpdateDocument` and `revisions.Restore` build the document at
   `docInfo.ServerSeq` as the system actor (`time.InitialActorID`) and push
   the edit as the system client. The RPCs share a read lock, and locks are
   per process, so two server writes built at the same head mint changes
   with the same actor and lamport, and therefore the same element tickets.
   Replaying both keeps two elements under one identity; a snapshot round
   trip drops one of them.
2. The push goes through `PushPull` without `DisableGC`, so `pullPack` stores
   a version vector row for the system client. Nothing detaches the system
   client, so that row holds the min version vector at the write's lamport
   and tombstones created later are never collected.

## Plan

- [x] Failing tests
  - [x] `TestUpdateDocumentFromStaleHead`: two updates from one head
  - [x] `TestConcurrentServerWrites`: updates and restores at once
  - [x] `TestServerWriteDoesNotPinGC`: client garbage after a server write
  - [x] `RunSystemVersionVectorIgnoredTest` (memory + Mongo): legacy row
- [x] `packs.WriteAsServer`: build at head, edit, size check, push; retry
      when a server write was stored after the build head
- [x] `pushPack`: refuse a server write when a system-actor change was
      stored after its build head (`ErrServerWriteConflict`)
- [x] `pushPack`: refuse a server write from an old epoch, so a compaction
      between build and push rebuilds it instead of dropping it
      (`TestServerWriteAcrossCompaction`, from review)
- [x] `pushPack`: refuse a server write when a client change in between may
      have removed a node it names (`TestServerWriteAfterCollectedRemoval`,
      from CodeRabbit on #2465)
- [x] Restore: refuse only on a Remove or replacing Set of a member it
      removes; remove only keys the revision lacks
      (`TestRestoreUnderRootWrites`, `TestRestoreRebuildsWhenNamedMemberReplaced`)
- [x] `pullPack`: skip min version vector tracking for the system client
- [x] `GetMinVersionVector` (memory + Mongo): ignore the system client row
- [x] Design doc + GC doc pointer
- [x] `make verify`, integration tests on a private MongoDB

## Dependencies

- Merge after #2466 and deploy with or after it (snapshot vector repair).
- Merge after #2464: across servers the head check can read a stale cached
  head, and only #2464's refusal of a moved `server_seq` protects the store.
  Order: #2466, #2464, this PR.

- Cross-pod correctness relies on `CreateChangeInfos` refusing a write whose
  expected `server_seq` moved instead of overwriting stored changes
  (#2464).
- Removing the system row's effect means a document whose only row was the
  system's now reaches the empty-vector path of `CreateSnapshotInfo` once a
  later server write no longer stores one (branch
  `fix-snapshot-version-vector`). Legacy rows still count there.

## Follow-ups

- Retry `ErrConflictOnUpdate` in `WriteAsServer` once
  #2464 lands.
- Migration that deletes legacy system rows from `versionvectors`;
  `hasVersionVectorRow` still counts them.
- Rolling deploy: old servers skip the head check and store system rows
  until every server is upgraded.
- `validateChangeActors` accepts client changes stamped with
  `InitialActorID` (pre-existing), so a client can still collide with a
  server write.
- No cross-server head-check test.
