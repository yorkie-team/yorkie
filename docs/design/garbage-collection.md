---
title: garbage-collection
target-version: 0.5.3
---

# Garbage Collection

## Before watch this document

In this document, the term referred to as `version vector` will be used throughout for explanatory purpose.
You'd better read [this](https://github.com/yorkie-team/yorkie/pull/981) first to understand concepts and usage of version vector.

## Summary

One of the most important issues in CRDT systems is handling tombstones. Tombstones are used to properly synchronize the document even when remote peer's operations refer to the elements that have already been locally deleted. This causes the problem that the document keeps growing even if elements are deleted.

Yorkie provides garbage collection to solve this problem.

### Goals

Implements garbage collection system that purges unused nodes not being referenced remotely.

### Non-Goals

For text types, garbage collection works slightly differently: refer to [this document](gc-for-text-type.md).

## Proposal Details

### Why We Need Version Vector rather than only use Lamport

Previously we used Lamport (`min_synced_seq`) to handle `Garbage Collection`. It was simple and lightweight to use, but it has crucial weakness that Lamport doesn't guarantee causality.
![prev-gc-issue](media/prev-gc-issue.jpg)

As you can see from the image above, `min_synced_seq` doesn't guarantee every client receives change.

### How It Works

Garbage collection checks that deleted nodes are no longer referenced remotely and purges them completely.

Server records the version vector of the last change pulled by the client whenever the client requests PushPull. And Server returns the min version vector, `minVersionVector` of all clients in response PushPull to the client. `minVersionVector` is used to check whether deleted nodes are no longer to be referenced remotely or not. A client may collect with it only after applying every change the server held when the vector was taken, which is why the server does not attach it to a push-only reply at all (see below).

## What is `minVersionVector`

Min version vector is the vector which consists of minimum value of every version vector stored in version vector table in database.

Conceptually, min version vector is version vector that is uniformly applied to all users. It ensures that all users have at least this version applied. Which means that it is safe to perform GC, for a replica that has itself pulled every change up to the server's head.

```
// GC algorithm

if (removedAt.lamport <= minVersionVector[removedAt.actor]) {
    runGC()
}
```

```
// how to find min version vector

min(vv1, vv2) =>
for (key in vv1 || key in vv2) {
    minVV[key] = min(vv1[key] || 0, vv2[key] || 0)
}

ex)
min([c1:2, c2:3, c3:4], [c1:3, c2:1, c3:5, c4:3])
=> [c1:2, c2:1, c3:4, c4:0]

```

Only replicas take part. The server's own writes (admin document update,
revision restore) push as the system client, which is never detached, so it
stores no row and a row stored by an older server is ignored. See
[Server Writes](server-writes.md).

## Seen implies never referenced again

`minVersionVector` covering a removal certifies that every replica has **seen**
it, not that every replica has **collected** it. A replica that has seen a
removal but not collected it yet still holds the tombstone, and an operation
it produces may name it after a peer has purged it (yorkie#2443). The premise
GC relies on is therefore the producer rule: once a replica has seen a node
dead, it never names that node in an operation it produces, including
operations replayed from the undo and redo stacks. Collecting with
`minVersionVector` is sound when all of these hold:

| | Condition | Status |
|---|---|---|
| I1 | A replica that applied removal `r` sees the node dead or no longer holds it | Holds for `Array` in the Go SDK (below) |
| I2 | A replica never names a node it has seen dead, history included | Holds for `Array` in the Go SDK (below), sets and undo and redo included. `Text` undo still breaks it in rare cases, and so do `Tree` undo and SDKs that predate the rule |
| I3 | An op created before its producer saw a removal reaches the log before that producer's row covers it, and no reply's vector covers a change the reply omits | Holds on the server ([below](#the-vector-never-covers-a-change-the-reply-omits)) |
| I4 | Every replica that can produce ops is in `minVersionVector` | Broken by `DisableGC` attachments (`Array` undo and redo allow for it, below) and clients whose row housekeeping deleted |
| I5 | A replica applies pulled changes before it collects | Holds since #2096 / #2195 |

For `Array` the Go SDK keeps I1 and I2 as follows:

- A `MoveAfter` LWW loser slot records the winning move as its `removedAt`,
  not its own ticket. That keeps I1: a replica that applied the winning move
  sees the slot dead. With three or more concurrent moves replicas can still
  record different `removedAt` values, as `main` already does for the
  original slot; collection stays safe because an earlier stamp needs
  `minVV` to cover that winner too.
- Append and `MoveLast` anchor on the last live slot, not the last node.
- A move whose target this replica has seen removed produces nothing. A dead
  `next` given to `MoveBefore` resolves to its nearest live predecessor.

Two more `Array` paths name an element's old slots:

- **A set on a moved element.** On the wire an `ArraySet` names the element's
  first slot, and every receiver inserts the value after that slot. Once the
  element has moved, the producer has seen that slot dead. The producer
  therefore inserts after the slot it sees the element in
  (`RGATreeList.SetAnchor`) and sends the set as an `Add` after that slot plus
  a `Remove` of the element, both at the set's ticket
  (`operations.ArraySet.Lower`). No peer collects that slot before the pair
  arrives, because the producer has not seen it dead. Slots made by a move in
  the same change do not count: with `[a,b,c]`, moving `b` to the end and
  setting it to `x` in one `Update` gives `[a,x,c]`, and the set is sent as an
  `ArraySet` unless an earlier change moved `b`. Locally and in the undo
  stacks the set stays one `ArraySet`. A received or stored `ArraySet` is
  never resolved any other way than by the first slot, so stored changes keep
  their result and SDKs that predate the rule place such a set the same way. A
  set those SDKs produce still names the first slot, and still diverges on a
  peer that collected it
  ([undo-redo.md](undo-redo.md#analysis-array-set--move-undo)).
- **Undo and redo anchors.** A stacked `Add`, `Move` or `ArraySet` keeps the
  anchor it captured and resolves it when replayed. If a peer may have
  collected it (this replica purged it, or the vector of a pack it sent covers
  the removal, or its own vector once it is detached), the anchor becomes the
  nearest live slot in front, or the slot recorded when it was purged. A
  document attached with `DisableGC` has no row in `minVersionVector`, so
  nothing waits for it: there every removal made by someone else counts as
  collected. A replay whose target or parent is dead is not
  run or sent. A slot left by a move may be recorded dead under different
  moves on different replicas, so a replay also needs to know which element
  the slot belonged to. Snapshots do not carry that; loading one rebuilds it
  from the `removedAt` chain (`LinkDeadSlots`).
- **`Text` restores.** A restore that recreates a purged piece skips nodes the
  restoring change has not seen. The issuer sends the nearest node before the
  piece that no peer can have purged, as both `from` and `to`: a live one, or a
  dead one whose removal it has not reported yet. A closer dead node would place
  the piece more exactly, but a peer may have purged it, and released JS and iOS
  SDKs reject a remote edit whose `from` or `to` names a missing node, on every
  redelivery. A receiver still reads `from`, then `to`. A restore edits no
  positional range, so it shifts no stacked undo entry.

The server does not lose anything when I1, I2 or I4 is broken: its stored
snapshots are not collected, and a cached document that breaks is rebuilt from
them ([below](#the-cached-document-is-collected-the-stored-one-is-not)).
Clients have no such copy: I4 (`DisableGC` attachments, returning clients), undo
and redo anchors in every type and SDKs that predate the rule are tracked
separately.

### A node inserted under a removed parent

A replica that already removed a parent creates a node inserted into it as a
tombstone (`Tree.Edit`). It stamps the node with the parent's `removedAt`, not
with the insert's ticket (yorkie#2327):

- The inserter keeps naming the node until it sees the removal.
  `minVersionVector` covers the insert long before that, but it covers the
  parent's `removedAt` only once the inserter has seen the removal too.
- On the inserter's replica the removal sweeps the node together with its
  parent and writes the same ticket. Both replicas then answer the same when a
  later delete asks whether its editor knew the tombstone. Splits copy the
  ticket, and `recreateFromSpan` follows the same rule.

Such a node can have a `removedAt` older than its `createdAt`. It was never
counted in `DocSize.Live`, so its pair is registered with `GCOnlySize`.

SDKs and servers without this rule stamp the insert's ticket, and snapshots
they wrote keep it. A replica that holds such a stamp can still collect the node
too early, but only until the inserter has pulled the removal.

## GC Responsibility by Response Type

GC responsibility is split between server and client depending on the response type:

- **Snapshot response**: The server runs GC with `minVersionVector` before serializing the snapshot. The client receives a clean state and skips GC (`!pack.hasSnapshot()` guard in the SDK).
- **Changes response**: The server sends `minVersionVector` in the response pack. The client runs GC locally using this vector after applying the changes.
- **Push-only response**: The server sends no `minVersionVector`, and the client takes the reply as a push ack only (confirmed local changes, client seq, removal flag) and skips GC. The vector can already cover a removal whose concurrent remote changes this client has not pulled; collecting the tombstone they anchor on would leave the next full pull unable to apply them (`node not found`), on every retry, since the server redelivers the same pack. The next full pull applies those changes first and then collects with that pull reply's `minVersionVector`. The server still records the pushing client's own vector into the minimum, so omitting it from the reply keeps no tombstone alive that was not already needed. SDKs also drop the vector on their own push-only path (yorkie-js-sdk#1393, #2096); that guard stays useful against servers older than this change.

This means the server must always GC the document before building a snapshot response. Without this, tombstones from applied changes would leak into the snapshot and persist on the client, since the client does not run GC for snapshot responses by design.

### The vector never covers a change the reply omits

A producer writes its row only after its changes are stored, so a change made
before its producer saw a removal is stored by the time that producer's row
covers the removal. The reply must therefore carry every change stored before
its vector was read, or the client collects a node that a later change still
anchors on (yorkie#2443, I3 above):

- **Changes response**: after reading `minVersionVector`, the server reads the
  document's server seq again and appends the changes other clients pushed
  after this request's push.
- **Snapshot response**: the server reads the vector it collects the snapshot
  with, then brings the snapshot up to the server seq stored at that point,
  and only then collects and serializes it. Of the request's own changes it
  applies only those the request stored: a client whose reply was lost sends
  the stored ones again, and drops them itself when it gets the snapshot.

### The cached document is collected, the stored one is not

`BuildInternalDocForServerSeq` collects the document it keeps in the snapshot
cache with `minVersionVector`. Stored snapshots have not been collected since
v0.6.13, so they always equal a replay of the stored changes from serverSeq 0.
Their stored vector can miss actors (it is empty when no client has a
`versionvectors` row), so loading one raises the vector to the snapshot's
tickets; see "Stored Snapshot Vector" in
[Disable GC on Attach](disable-gc-on-attach.md). A document nobody is attached
to is then collected with that full vector, as one whose clients all caught up
would be; a detached client's change anchored on a collected node is handled by
the rebuild above.
The cache can therefore be wrong without anything being lost, and it is treated
that way. v0.7.31 to v0.7.33 did not collect it either, and held every
tombstone of a long-lived document in memory.

A stored change can anchor on a node that `minVersionVector` already covers: its
producer had seen the removal but had not purged the node (an SDK without the
producer rule, or a stored log such as yorkie#2443). On the collected copy such
a change fails, or rarely lands elsewhere without an error:

| What happens | What the server does | `reason` |
|---|---|---|
| The cached document cannot be copied, or a change fails on it | evicts it and rebuilds from the closest stored snapshot | `cache` |
| A change names what the cached document collected (below) | the same, or evicts it if the snapshot check finds it first; expected, not a fault | `collected` |
| The cached document differs from the one built for a snapshot | evicts it | `mismatch` |
| A change fails on a stored snapshot (collected before v0.6.13) | rebuilds from serverSeq 0 | `stored` |

Each is logged and counted in `yorkie_snapshot_rebuilds_total{reason}`. Database
errors and cancelled requests do not trigger a rebuild. The comparison runs once
per stored snapshot, so a copy that differs can be read, and sent in a snapshot
response, until then.

- A stored change that names what the copy collected costs one rebuild. The
  copy no longer knows what stood around it, so the change can land elsewhere
  than a replay does: in `abcd`, type `P` after the `a`, delete the `a` and
  undo, and the copy has `Pabcd` instead of `aPbcd`. Replayed operations mark
  the root (`Root.MarkNamedCollected`) when an undo restores a piece of a
  `Text` or a `Tree` node or text range that is gone, and when an `Add` or an
  `ArraySet` names a slot that is gone. The last comes from SDKs before
  v0.7.34, whose `ArraySet` names the element's first slot after the element
  has moved; `insertAfter` would put the value after the element's current
  slot instead. The restored content is live in the rebuilt document, so it
  costs nothing more until it is deleted and collected again. Other names of
  collected nodes either fail, and the copy is rebuilt for `cache`, or resolve
  to the same place: a `Tree` position whose piece is gone floors onto the
  piece before it, at its end, which the purge barrier keeps equal.
- A build is not collected while changes are stored after it. One of them may
  name a node the vector covers, because the vector counts what a producer saw
  by the time it pushed, not by the time it made the change. A snapshot pull
  builds at the server seq before its own push, so that build stays whole
  when the request pushed a change. The pull then keeps the document it
  answers with, which it collected as
  [above](#the-vector-never-covers-a-change-the-reply-omits): every attach
  answered with a snapshot, presence change or not, leaves a collected cached
  document.
- What is written back, the compacted document and a revision made on request,
  is built with `BuildUncollectedDoc`, which does not use the cache.
- `--backend-snapshot-disable-gc` turns collection of the cached document off,
  along with that of the snapshots sent to clients.

A rebuild reads the stored changes with the same range query as any build and
does not expect `serverSeq` of them: a presence-only change takes a server seq
but is not stored, so the #2443 document has server_seq 407 and 83 stored
changes.

`DocSize.GC` in the admin and cluster document summaries is read from the cached
document, so it counts only what `minVersionVector` cannot collect yet.
`DocSize.Live`, which `MaxSizeLimit` checks, does not depend on collection.

## An example of garbage collection:

### State 1

![garbage-collection-1](media/garbage-collection-1.png)

In the initial state, both clients have `"ab"`.

### State 2

![garbage-collection-2](media/garbage-collection-2.png)

`Client a` deletes `"b"`, which is recorded as a change with versionVector `{b:1}`. The text node of `"b"` can be referenced by remote, so it is only marked as tombstone. And the `Client a` sends change `3a` to server through PushPull API and receives as a response that `minVersionVector` is `{a:1, b:1}`. Since all clients did not receive the deletion `change 3a`, the text node is not purged by garbage collection.

Meanwhile, `client b` inserts `"c"` after textnode `"b"` and it has not been sent (pushpull) to server yet.

### State 3

![garbage-collection-3](media/garbage-collection-3.png)

`Client b` pushes change `3b` to server and receives as a response that `minVersionVector` is `{a:1, b:1}`. After the client applies change `3a`, the contents of document are changed to `ac`. This time, all clients have received change `3a`. Since node "b" is removed at `3a`, it's still marked as tombstone for every clients, because `minVersionVector[a] = 1 < 3`

### State 4

![garbage-collection-4](media/garbage-collection-4.png)

`Client a` pulls change `3b` from Server. `minVersionVector` is still `{a:1, b:1}`, so no GC happens.

### State 5

![garbage-collection-4](media/garbage-collection-5.png)

`Client b` pushpull but nothing to push or pull. `minVersionVector` is now `{a:3, b:1}`, node "b" removedAt is `3@a`, and `minVersionVector[a] = 3 >= 3`, thus `client b` meets GC condition

### State 6

![garbage-collection-4](media/garbage-collection-6.png)

`Client a` pushpull but nothing to push or pull. `minVersionVector` is now `{a:3, b:3}`, node "b" removedAt is `3@a`, and `minVersionVector[a] = 3 >= 3`, thus `client a` meets GC condition
