# Record server_seq and epoch on revisions

**Created**: 2026-12-12

yorkie#2448 added `(epoch, server_seq)` anchors to admin `ListChanges`
(`docs/design/actor-change-query.md`). Apps want "what changed since
revision R", but revisions did not record where in the history they were
taken. This task records both on every new revision.

## Plan

- [x] Proto: `RevisionSummary.server_seq = 6`, `epoch = 7`; `make proto`
      (connect files unchanged)
- [x] Storage: `RevisionInfo.ServerSeq/Epoch`, `types.RevisionSummary`,
      `converter.ToRevisionSummary`
- [x] `Database.CreateRevisionInfo` takes `serverSeq, epoch`; memory and
      mongo backends store them
- [x] Callers: `revisions.Create` records `docInfo.ServerSeq/Epoch` (the
      state it builds); `storeRevision` in `server/packs/snapshot.go` records
      `doc.Checkpoint().ServerSeq` (the snapshot's seq, also in the
      `snapshot-<seq>` label) and `docInfo.Epoch`
- [x] Tests: `testcases.RunRevisionInfoTest` on both backends; manual and
      auto revision assertions in `test/integration/revision_test.go`;
      `ListChanges` from a revision anchor in `change_query_test.go`
- [x] Design doc: revision anchor implemented; client-key guidance (fixed
      keys for server-side agents, opaque keys for people)

## Notes

- Revisions created before v0.7.32 carry 0 for both fields. `previous_seq = 0`
  with `expected_epoch = 0` lists the whole history of a never-compacted
  document, so callers should treat 0 as "no anchor" rather than rely on it.
- Restore does not create a revision, so it has no new caller.
