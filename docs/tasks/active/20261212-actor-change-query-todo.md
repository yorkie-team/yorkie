# Actor change query: filtered change digests on admin ListChanges

**Created**: 2026-12-12

Phase 1 of `docs/design/actor-change-query.md`: let an admin caller list a
document's changes by actor or client key, as cheap digests, anchored on
`(epoch, server_seq)` so a compaction cannot shorten a review window
silently.

## Plan

- [x] Design doc and README entry
- [x] Contract: proto (`ListChangesRequest` filters, `ChangeView`,
      `ChangeDigest`, `HistoryRange`), `types.ChangeQuery`/`ChangeDigest`/
      `HistoryRange`, converters, `database.ChangeInfoQuery`, DB interface,
      `packs.QueryChanges` signature and `ErrHistoryCompacted`
- [ ] DB: `FindChangeInfosByQuery` and `FindDistinctActorIDsOfDoc` for memory
      and MongoDB, with shared testcases
- [ ] Server: `packs.QueryChanges` (epoch check, key resolution, digests,
      limit paging, `next_seq`) and the admin `ListChanges` handler
- [ ] Admin client `ListChangeDigests` and CLI `yorkie document changes`
- [ ] Integration tests: filters, paging both ways, digests, epoch mismatch
      after compaction, legacy requests unchanged
- [ ] `make verify`, `make test` (MongoDB), self review (max 3 rounds)
- [ ] PR

## Out of scope

Phase 2 (`GetChangeDiff`), revert, browser access, revision anchors,
dashboard UI (separate repo).
