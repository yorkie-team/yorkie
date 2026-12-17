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
- A failed write cannot block later pushes to the document for good, and
  clearing what it left cannot lose a committed change, whatever the clocks.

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
3. **Reclaim abandoned changes behind a write fence.** A write that fails in
   a way the node cannot clean up (the delete fails, the compare-and-set
   returns an error that may or may not have applied, or the process dies)
   leaves changes past `server_seq`. An insert-only store would then refuse
   every later push at that seq. So when an insert is refused, the node
   collects the changes past its head that look abandoned (ObjectID time
   older than one minute), then increments `documents.write_fence` with a
   compare-and-set on `server_seq` and the fence it read, then deletes the
   collected changes by `_id` and retries the insert once. Every push's
   compare-and-set also filters on the fence it read before its insert, so a
   write whose change was collected can no longer commit: it read the fence
   before the increment. A write that committed first moved `server_seq`,
   and the increment matches nothing. Changes inserted after the collection
   are not deleted. Safety does not depend on clocks: the age only decides
   which changes look abandoned, and a wrong guess refuses a live write
   (which retries) instead of losing it. A document written before the field
   existed has no `write_fence`, which the filter reads as zero; `$inc`
   creates it. Compaction only `$set`s other fields of the row, so it keeps
   the fence.
4. **Cache after commit.** The change and presence caches are filled only
   after the compare-and-set succeeds. On `ErrConflictOnUpdate` the document
   cache entry is dropped, so the retry reads the stored document.

The contract other code may rely on:

> `CreateChangeInfos` never replaces or deletes a committed change, and an
> acknowledged push always has its changes at the seqs it was given. When the
> stored `server_seq` (or write fence) differs from the one the call started
> from, it returns `ErrConflictOnUpdate` and the node's caches hold none of
> the call's changes. It then deletes the changes it inserted. If that delete
> fails or the process dies first, a change past the head stays until a later
> push reclaims it. A change at a presence-only seq at or below the head stays
> for good and reads as part of the history.

The guarantee holds only once every node runs this implementation. During a
rolling upgrade an older node still upserts its changes, so it can replace a
stored change as before, and its compare-and-set does not check
`write_fence`, so it can commit after a newer node reclaimed its change. Roll
out with that window in mind, or drain the older nodes before relying on the
contract.

Two caveats are not closed. A stale insert that lands on a presence-only seq
at or below the stored head is visible from its insert to its delete. Readers
cannot tell it from a committed change, and a node that reads the range in
that window keeps it in its change cache until the entry is evicted. The
refused push is then retried and the same change is delivered again at a new
seq. The node logs a warning when a refused change sat at or below the head.
Second, the `_id` time is the storing node's clock, not the database's, so
across nodes the change times in the change query can disagree with
`server_seq` order by their clock skew; order by `server_seq`.

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| A stale change on a presence-only seq at or below the head is read by another node before its delete, and that node caches it | Needs a stale node and a read in the window; logged by the refusing node. Before this change the row stayed for good. Closing it needs a row per presence-only seq or a commit marker per change, both a write on the hot path |
| The delete of such a change fails, or the process dies before it | The change stays below the head for good; reclaim only clears past the head |
| A live write looks abandoned (clock skew, a stall over a minute) | The fence refuses its compare-and-set; it retries. Nothing committed is lost |
| A document stays refused for up to a minute after a write left an abandoned change | Only after an ambiguous failure or a crash; the refusal is `ErrConflictOnUpdate` |

### Design Decisions

| Decision | Reason |
|----------|--------|
| Keep the commit on `documents.server_seq` after the changes are written | Readers bound their reads by it, so changes are never visible before they are complete |
| Delete by node-minted `_id` | It names exactly the rows this call inserted, never another write's row at the same seq |
| Fence the document row before deleting, delete only collected `_id`s | A write in flight across the reclaim cannot commit, and a write that starts after it keeps its rows, without trusting any clock |
| Reclaim only past the stored head; age as a liveness guard | Rows at or below the head may be committed; the age keeps two live pushes from fencing each other off |
| Mint `_id` on the node rather than in MongoDB | The delete needs the IDs; a database-assigned time would need a second per-change field. The change query shows the time at second precision only |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| Keep the upsert, use `$setOnInsert` | It matches an abandoned change past the head without writing, so the compare-and-set would then commit that abandoned change in place of the pushed one |
| Claim the seq range on `documents` first, then insert | Readers on other nodes would see `server_seq` move before the changes exist, read the gap and advance their checkpoint past changes they never got |
| Multi-document transaction | `changes` is sharded by `doc_id` and `documents` separately, so every push would pay a distributed transaction; the backend moved off transactions for push throughput (#1356) |
| Reclaim by age alone, without a fence | Unsafe: a write stalled past the age, or on a node whose clock is behind, has its change deleted and then commits the empty seq |
| Insert only, without reclaiming | A change left by a failed write refuses every later push at its seq: the reason #1356 went back to the upsert |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.
