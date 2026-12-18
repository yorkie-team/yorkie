---
title: server-writes
target-version: 0.7.34
---

# Server Writes

## Problem

The server edits documents itself in two places: the admin `UpdateDocument`
RPC (`documents.UpdateDocument`) and revision restore (`revisions.Restore`).
Both build the document at the head they read, edit it as the system actor
(`time.InitialActorID`) and push the edit through `PushPull` as the system
client (`database.SystemClientInfo`). Two things went wrong with that.

**Duplicate tickets.** A change's ID is its lamport and actor, and every
element it creates takes its ticket from them. All server writes share one
actor, so the lamport alone keeps them apart, and it comes from the head the
write was built at. The RPCs hold only a shared read lock on the document, and
locks are per process: the admin RPC sends no shard key, so it can run on a
server that does not own the document. Two writes built at the same head
therefore mint the same tickets, and both are stored. Replaying them keeps two
elements under one identity; a snapshot round trip keeps one of them, so the
document loses content and later edits land on the wrong element.

**Pinned GC.** The push went through `pullPack` without `DisableGC`, so it
stored a `versionvectors` row for the system client. Rows are removed when a
client detaches, and the system client never does. Its row held the min
version vector at the write's lamport, so tombstones created after the first
server write were never collected, until compaction, purge or another server
write moved the row.

### Goals

- No two stored server writes share a lamport, on one server or across
  servers.
- The system client never holds the min version vector back, including on
  documents that already have a row for it.

### Non-Goals

- Giving server writes actors of their own.
- Changing what `CreateSnapshotInfo` stores when a document has no version
  vector row.

## Design

### Every server write goes through `packs.WriteAsServer`

`WriteAsServer(ctx, be, project, docInfo, edit)` builds the document at
`docInfo.ServerSeq` as the system actor, calls `edit`, measures the result with
`CheckLiveSize`, and pushes it push-only as the system client. Both callers
use it, so the rules below hold for every server write.

### A server write is refused once another one overtakes it

In `pushPack`, under `DocPushKey` and after the epoch check, a push from the
system client reads the changes stored between its build head and the current
head. If any of them is a system-actor change, the push returns
`ErrServerWriteConflict` and stores nothing. `WriteAsServer` then reads the
document again and rebuilds the write at the new head, up to five attempts.

Client changes in between cannot collide with it: they carry their own
actors. Only another server write can share its actor, and every server write
stored before this one is then part of the head it is rebuilt at, so its
lamport is higher than theirs.

### A server write is refused once a client may have removed a node it names

A client edit built at an older checkpoint is safe because that client's own
version vector row keeps the min version vector below every removal it has
not seen, until its edit is stored. A server write has no row (see below), so
while it is in flight a client may remove a node the write names, every
client may see that removal, and a client may collect the node. A write
stored after that names a node the client no longer has, and the client stops
syncing ("child not found").

So the check also reads what the write names among the nodes that existed at
its build head, and refuses it when a client change in between may have
removed one of them:

- An admin update sets root members. It names only the root, which is never
  removed, so client changes never refuse it.
- A restore sets the keys the revision has, which names only the root, and
  removes by ticket only the members whose keys the revision lacks. Only a
  `Remove` of one of those members, or a `Set` that replaces the value under
  one of their keys, can remove one, so only such a change refuses the
  restore. Writes to other root keys, including keys the revision sets, and
  edits inside members do not.
- Any other write is refused by any operation-carrying client change in
  between, because the ancestors of the nodes it names are not known there.

Presence-only changes never refuse a write. When the check passes, every node
the write names is still live at the head it is stored on, under
`DocPushKey`, so no client can have collected it. Once stored, the write is
an ordinary stored change: a reply never carries a vector that covers a
change it omits, so a client applies the write before it can collect a node
removed concurrently with it.

### A server write is refused once a compaction overtakes it

A compaction between the build and the push moves the document to a new
epoch. Housekeeping compacts documents no client has attached, which are the
documents admin writes usually touch. A client push from the old epoch has
its changes discarded and gets `ErrEpochMismatch` from the pull, but a
server write pushes only and a push-only reply skips that check, so the
write used to be dropped while its caller reported success. `pushPack` now
returns `ErrServerWriteConflict` for a server write from an old epoch, and
`WriteAsServer` rebuilds it at the new epoch like any other refusal. Nothing
of the refused write is stored, so the rebuild is safe, and the admin's intent
(set this root) holds on the compacted document as well as on the old one.

### Attempts

A refusal for another server write or a compaction costs one attempt per
such writer or compaction. A restore is also refused when a client removes
or replaces a member the revision lacks; a client that keeps replacing such a
key can still make a restore give up. A writer that has not landed within
five attempts gives up. A writer that runs out
returns `ErrServerWriteConflict` (`FailedPrecondition`) to the caller.

### Across servers

On one server the check and the store run under `DocPushKey`, so the check
sees every write stored before. Another server may store a write between this
server's check and its store, or this server may read a stale head from its
document cache. Neither the check nor a per-process lock can see that.

Correctness there relies on `CreateChangeInfos` refusing, with
`ErrConflictOnUpdate`, a write whose expected `server_seq` has moved instead
of overwriting the changes stored there. That guarantee comes from a separate
change (#2464). Until it lands, MongoDB writes the
changes before its conditional document update, so a write that loses this
race can overwrite a stored change and still return `ErrConflictOnUpdate`;
that window is the same one client pushes have today.

`WriteAsServer` therefore does not retry `ErrConflictOnUpdate`: before that
change, the refused write may already be stored, and a retry would store it
twice. The caller gets the error, and the document cache is cleared, so a
retried request builds at the real head. Once that change lands, retrying
`ErrConflictOnUpdate` in `WriteAsServer` becomes safe and is the follow-up.

### The system client is not a GC participant

`pullPack` skips `UpdateMinVersionVector` for the system client. It is not a
replica: it is never stored, never detaches, and discards the reply.

`GetMinVersionVector` (memory and MongoDB) ignores a row whose `client_id`
is the system client's ID, and MongoDB keeps it out of `vectorCache`. Rows
that earlier servers stored stay in the collection but no longer count.
Purge removes them with the document.

`hasVersionVectorRow`, which decides whether a snapshot keeps its version
vector, still counts a legacy system row. A document that has one keeps the
vector it stores today. A new document whose only writers are the server and
GC-free clients now has no row, so its snapshots take the empty-vector path
like a document that never had a server write.

That path loses Text and Tree deletions when the document is rebuilt from
such a snapshot after a cache miss, which #2466 repairs on the read side.
Taking the system row out puts more documents on that path, so this change
must merge after #2466 and deploy with it or after it.

It must also merge after #2464. Across servers the head check can read a
stale cached head and pass, and only #2464's refusal of a moved `server_seq`
keeps such a write from overwriting changes stored after that head. The merge
order is #2466, then #2464, then this change.

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| A server write on a busy document keeps being refused | Another server write or a compaction refuses any server write. A restore is also refused by a client change that removes a member the restore removes or sets a key the restore removes. Unrelated client changes and presence changes do not refuse the write; a writer that has not landed within five attempts gives up |
| A large document is rebuilt on every attempt | Rebuilds after the first read the snapshot cache the first build filled |
| Cross-server store races | Needs `CreateChangeInfos` to refuse a moved `server_seq` instead of overwriting (#2464); merge after #2464 |
| A compaction between build and push drops the write | Refused like a conflict and rebuilt at the new epoch |
| A client collects a node the write names before it is stored | Refused when a change in between may have removed such a node, and rebuilt |
| More documents store snapshots with an empty vector, losing Text and Tree deletions after a cache miss | Merge after #2466 and deploy with or after it |
| Rolling deploy | Old servers skip the head check and still store system rows until every server is upgraded |
| Legacy system rows stay in `versionvectors` | They no longer count for GC; purge removes them with the document |

### Design Decisions

| Decision | Reason |
|----------|--------|
| Refuse on an intervening system change, not on any head move | Client and presence changes move the head constantly on a live document |
| Retry in `WriteAsServer`, not in the RPC | One place covers both callers; the refusal stores nothing, so a rebuild is safe |
| Ignore the system row when reading | Fixes documents that already have one without a migration |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| A transient version vector row for the in-flight write | MongoDB caches rows per server and admin writes can run on a server that does not own the document, so the owner would not see the row; a row left by a crashed server pins GC until something ages it out |
| A fresh actor per server write | Adds a version vector entry per write to every client for good, and actor change queries read the system actor as "server" |
| Hold `DocPushKey` from build to store | Blocks every push to the document while a large cold document is built, and is per process, so it does not cover other servers |
| Refuse when the head moved at all | Refuses on every client or presence change in between, so writes on a live document fail |
| Push with `DisableGC` from the callers | Leaves the rule to each caller; the check in `pullPack` covers any server write |
| Migrate legacy system rows away | Needs a deploy step; ignoring them on read fixes GC without one |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.
