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
- A push refused with `ErrConflictOnUpdate` keeps none of its changes in the
  node's caches and deletes the ones it stored (best effort), so the caller
  can retry it as is.
- A failed write cannot block later pushes to the document for good, and
  clearing what it left cannot lose a committed change, whatever the clocks.

### Non-Goals

- Retrying a refused push on the server. The caller still gets
  `ErrConflictOnUpdate` and retries with a fresh `DocInfo`.
- Making the push and the client checkpoint update one atomic step.

## Design

The commit point stays where it was: the readers a pull uses never read past
`documents.server_seq`, so moving it is what publishes the changes. The bound
comes from the caller: `FindChangeInfosBetweenServerSeqs` and
`FindLatestChangeInfoByActor` take it, `FindChangeInfosByQuery` applies it only
when `MaxServerSeq` is set, and `FindActorIDsByDocRefKey` has none, so it can
list the actor of a change not committed yet. A bounded reader can still read a
refused insert at a presence-only seq at or below the head (see the caveats).
What changes is how the changes get there and what happens when the move
fails.

1. **Insert, never upsert.** Each change is inserted with an `_id` the node
   mints. The unique index on `(doc_id, project_id, server_seq)` refuses an
   insert at a taken seq, where an upsert replaced the change there.
2. **Discard on refusal.** When an insert is refused, or the compare-and-set
   matches nothing, the node deletes its own changes, on a context detached
   from the request's. None of them is committed: only this call's
   compare-and-set commits them. The delete matches each change by its
   `_id`, server seq, actor and client seq, so it never touches a change of
   another write at the same seq, including one an older node upserted over
   this call's row while keeping its `_id` (see the rollout caveat). This also
   clears a refused change that landed on a presence-only seq, which has no
   row of its own and so does not refuse the insert.
3. **Reclaim leftovers behind a write fence.** A write that fails in a way
   the node cannot clean up (the delete fails, the compare-and-set returns an
   error that may or may not have applied, or the process dies) leaves
   changes past `server_seq`. They have to go before anything commits their
   seqs: an insert-only push would be refused there for good, and a push that
   takes the seq without inserting (presence-only, or no operations and no
   presence) would commit the leftover as history, so the leftover's client
   gets it twice when its retry lands at a new seq. So the node reclaims the
   other writes' changes in the seqs it takes, (head, new head]: when its
   insert is refused, and before the compare-and-set of every call that has
   a seq without an insert of its own. Reclaiming collects those changes,
   then increments `documents.write_fence` with a compare-and-set on
   `server_seq` and the fence it read, then deletes the collected changes by
   `_id`; an insert is then retried once. Every push's compare-and-set also
   filters on the fence it read before its insert, so a write whose change
   was collected can no longer commit: it read the fence before the
   increment. A write that committed first moved `server_seq`, the increment
   matches nothing, and the call is refused with nothing deleted. Changes
   inserted after the collection are not deleted. The fence protects only
   writers that run this code (see the rollout caveat). Nothing reads a clock: a
   live write that loses its change this way is refused and retries; two
   writes racing at the same head end with one committed. A document written
   before the field existed has no `write_fence`, which the filter reads as
   zero; `$inc` creates it. Compaction only `$set`s other fields of the row,
   so it keeps the fence. The check costs presence-only pushes, the hottest
   path, one range read on the `(doc_id, project_id, server_seq)` index that
   normally finds nothing; operation-only pushes pay nothing extra.
4. **Cache after commit.** The change and presence caches are filled only
   after the compare-and-set succeeds. On `ErrConflictOnUpdate` the document
   cache entry is dropped, so the retry reads the stored document.

The contract other code may rely on:

> `CreateChangeInfos` never replaces or deletes a committed change, and an
> acknowledged push always has its changes at the seqs it was given. When the
> stored `server_seq` (or write fence) differs from the one the call started
> from, it returns `ErrConflictOnUpdate` and the node's caches hold none of
> the call's changes. It then deletes the changes it inserted (best effort).
> If that delete fails or the process dies first, a change past the head
> stays until the next push that takes its seq reclaims it. A change at a
> presence-only seq at or below the head stays for good and reads as part of
> the history; that includes one inserted after a presence-only push checked
> its seqs and before that push committed them.

The guarantee holds only once every node runs this implementation. During a
rolling upgrade an older node still upserts its changes, so it can replace a
stored change as before, and its compare-and-set does not check
`write_fence`, so it can commit after a newer node reclaimed its change. An
older node's upsert can also land on a newer node's uncommitted row and keep
its `_id`; the newer node's discard then spares it, as it matches actor and
client seq too, unless the older node wrote the very same change of the same
client (a retry), which the discard then deletes from a committed seq. Roll
out with that window in mind, or drain the older nodes before relying on the
contract.

Three caveats are not closed. A stale insert that lands on a presence-only seq
at or below the stored head is visible from its insert to its delete. Readers
cannot tell it from a committed change, and a node that reads the range in
that window keeps it in its change cache until the entry is evicted. The
refused push is then retried and the same change is delivered again at a new
seq. The node logs a possible exposure when a refused change sat at or below
the head. Second, a presence-only push checks its seqs for other writes'
changes before its compare-and-set, not at it. A push that inserts at one of
those seqs in between (it read the same head and fence) is refused, but its
change is readable from the presence-only commit to its discard, and stays for
good if the discard does not run: the process dies, the delete fails, or its
compare-and-set returns an error and it keeps the change. Third, the `_id` time is the storing node's clock, not the database's, so
across nodes the change times in the change query can disagree with
`server_seq` order by their clock skew; order by `server_seq`.

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| A stale change on a presence-only seq at or below the head is read by another node before its delete, and that node caches it | Needs a stale node and a read in the window; logged by the refusing node. Before this change the row stayed for good. Closing it needs a row per presence-only seq or a commit marker per change, both a write on the hot path |
| The delete of such a change fails, or the process dies before it | The change stays below the head for good; reclaim only clears past the head |
| A reclaim fences off a write that was about to commit | That write is refused and retries; nothing committed is lost. Two nodes write one document at once only with stale routing |
| Presence-only pushes pay a range read | Indexed, usually empty; the alternative is committing leftovers as history |
| A push inserts at a presence-only push's seq between that push's check and its commit | Needs two writers at the same head and fence; the change is readable until its discard, for good if the discard does not run. Closing it needs a second range read after the commit (bounds it to the presence-only push dying) or a row per presence-only seq |

### Design Decisions

| Decision | Reason |
|----------|--------|
| Keep the commit on `documents.server_seq` after the changes are written | The readers a pull uses bound their reads by it, so changes are never visible to them before they are complete |
| Delete by node-minted `_id` | It names exactly the rows this call inserted, never another write's row at the same seq |
| Fence the document row before deleting, delete only collected `_id`s | A write in flight across the reclaim cannot commit, and a write that starts after it keeps its rows, without trusting any clock |
| Reclaim only in (head, new head], with no age threshold | Rows at or below the head may be committed. An earlier age threshold (one minute by ObjectID time) refused pushes at a leftover's seq for that long, longer with clock skew, including the client's own retry; the fence makes it unnecessary for safety |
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
