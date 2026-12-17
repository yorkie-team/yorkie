---
title: change-store-conflict
target-version: 0.7.34
---

# Change Store Conflict

## Problem

`CreateChangeInfos` in the MongoDB backend numbers the pushed changes from
the server seq of the `DocInfo` it reads, which comes from the node's
document cache. It wrote each change with an upsert keyed on
`(project_id, doc_id, server_seq)` and only then moved `documents.server_seq`
with a compare-and-set on the seq it started from.

That cached `DocInfo` can be behind the stored document: another node took
over the document, an admin write landed on a node that does not own it, or
a cache entry raced. The compare-and-set then refuses the write with
`ErrConflictOnUpdate`, but the upsert has already replaced the change the
other node stored at that seq. The stored history then holds a change that
was never applied in order, and the change another client was acknowledged
for is gone. The refused changes also stayed in the node's change and
presence caches, so the node served them on later pulls.

The memory backend does not have the problem: it reads the document inside
an exclusive `go-memdb` write transaction and inserts rows with fresh IDs, so
its `DocInfo` is never stale and nothing is replaced.

### Goals

- A push never replaces a change already stored.
- A push refused with `ErrConflictOnUpdate` keeps none of its changes, in the
  database or in the node's caches, so the caller can retry it as is.
- A failed write cannot block later pushes to the document for good.

### Non-Goals

- Retrying a refused push on the server. The caller still gets
  `ErrConflictOnUpdate` and retries with a fresh `DocInfo`.
- Making the push and the client checkpoint update one atomic step.

## Design

The commit point stays where it was: readers never read past
`documents.server_seq`, so moving it is what publishes the changes. What
changes is how the changes get there and what happens when the move fails.

1. **Insert, never upsert.** Each change is inserted with an `_id` the node
   mints. The unique index on `(doc_id, project_id, server_seq)` refuses an
   insert at a taken seq, where an upsert replaced the change there.
2. **Discard on refusal.** When an insert is refused, or the compare-and-set
   matches nothing, the node deletes its own changes by the `_id`s it
   minted, on a context detached from the request's. None of them is
   committed: only this call's compare-and-set commits them. A change of
   another write at the same seq has a different `_id` and is not touched.
   This also clears a refused change that landed on a presence-only seq,
   which has no row of its own and so does not refuse the insert.
3. **Reclaim abandoned changes.** A write that fails in a way the node cannot
   clean up (the delete fails, the compare-and-set returns an error that may
   or may not have applied, or the process dies) leaves changes past
   `server_seq`. An insert-only store would then refuse every later push at
   that seq. When an insert is refused, the node reads `server_seq` from the
   database. If it still equals the seq the push started from, the refusal
   came from a change past the head; the node deletes the changes past the
   head older than one minute (by their ObjectID time) and retries the
   insert once. A younger change may belong to a write about to commit, so
   it is left and the push is refused.
4. **Cache after commit.** The change and presence caches are filled only
   after the compare-and-set succeeds. On `ErrConflictOnUpdate` the document
   cache entry is dropped, so the retry reads the stored document.

The contract other code may rely on:

> `CreateChangeInfos` never replaces a stored change. When the stored
> `server_seq` has moved past the one the call started from, it returns
> `ErrConflictOnUpdate`, the database keeps none of the call's changes (best
> effort: a failed delete leaves them past the head, where step 3 clears
> them), and the node's caches hold none of them.

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| A refused change sits at a presence-only seq between its insert and its delete, and a reader on another node pulls it in that window | The window is one round trip and needs a stale node; before this change the row stayed for good |
| A write stalls for more than a minute between its insert and its compare-and-set, its changes are reclaimed, and the compare-and-set then commits seqs without rows | The gap is one round trip; a minute leaves a wide margin. A stall that long would also make the request time out at the client |
| A document stays refused for up to a minute after a write left an abandoned change | Only after an ambiguous failure or a crash; a refusal returns `ErrConflictOnUpdate` and the push is retried |

### Design Decisions

| Decision | Reason |
|----------|--------|
| Keep the commit on `documents.server_seq` after the changes are written | Readers bound their reads by it, so changes are never visible before they are complete |
| Delete by node-minted `_id` | It names exactly the rows this call inserted, never another write's row at the same seq |
| Reclaim only past the stored head and only old rows | Rows at or below the head are committed; young rows past it may belong to a write in flight |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| Keep the upsert, use `$setOnInsert` | It matches an abandoned change past the head without writing, so the compare-and-set would then commit that abandoned change in place of the pushed one |
| Claim the seq range on `documents` first, then insert | Readers on other nodes would see `server_seq` move before the changes exist, read the gap and advance their checkpoint past changes they never got |
| Multi-document transaction | `changes` is sharded by `doc_id` and `documents` separately, so every push would pay a distributed transaction; the backend moved off transactions for push throughput (#1356) |
| Insert only, without reclaiming | A change left by a failed write refuses every later push at its seq: the reason #1356 went back to the upsert |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.
