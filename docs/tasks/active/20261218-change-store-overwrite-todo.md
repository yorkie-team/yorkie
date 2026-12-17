# Stop a stale node from overwriting stored changes

**Created**: 2026-12-18

`CreateChangeInfos` (MongoDB) numbered pushed changes from the cached
`DocInfo`, upserted each change on `(project_id, doc_id, server_seq)` and only
then compare-and-set `documents.server_seq`. A node whose cached `DocInfo` was
behind replaced the change another node had stored at that seq before the
compare-and-set refused it with `ErrConflictOnUpdate`, and kept the refused
changes in its change and presence caches. Design:
`docs/design/change-store-conflict.md`.

## Plan

- [x] Reproduce against MongoDB with two clients standing in for two nodes:
      `TestClient_CreateChangeInfosAcrossNodes` (stored change at seq 4
      replaced by the stale node's, stale op change left at a presence-only
      seq, stale presence change served from the presence cache). All three
      failed before the fix
- [x] Insert changes with node-minted `_id`s instead of upserting
- [x] Delete the call's own changes when the insert or the compare-and-set
      is refused
- [x] Reclaim changes past the stored head older than a minute, then retry
      the insert once; `TestClient_CreateChangeInfosAbandonedChange`
- [x] Review fix: the age-only reclaim could delete a live write's change
      and let it commit an empty seq. Collect, then increment
      `documents.write_fence` under a compare-and-set on `server_seq` and the
      fence, then delete the collected `_id`s; every push's compare-and-set
      filters on its fence. `TestClient_CreateChangeInfosReclaimRace` (hooks
      after the insert and after the reclaim delete) failed on the age-only
      reclaim (seq 1 committed, no change) and passes with the fence
- [x] Log when a refused change sat at or below the stored head; design doc
      states the presence-only-seq caveat and the node clock in `_id`
- [x] Fill the change and presence caches only after the compare-and-set
- [x] Memory backend: checked, safe (exclusive write transaction reads the
      document itself, rows get fresh IDs); no change
- [x] Design doc and README index; `actor-change-query.md` note on `_id`
- [x] `make verify`; integration tests for `server/backend/database/...` and
      `test/integration/...`

## Notes

- Only caller is `pushPack` (`server/packs/pushpull.go`). On
  `ErrConflictOnUpdate` it returns the error; the client checkpoint is not
  advanced, so the client re-sends the same changes and the retry reads the
  stored document because the cache entry was dropped.
- Not touched: `CreateSnapshotInfo` (another branch edits it).
