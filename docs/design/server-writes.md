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

Client changes in between do not refuse the write. They carry their own
actors, so the server write is a concurrent edit to them, like any client
edit built at an older checkpoint. Only another server write can share its
actor, and every server write stored before this one is then part of the
head it is rebuilt at, so its lamport is higher than theirs.

Each refusal means another write was stored, so a writer is refused at most
once per concurrent writer and lands within five attempts when there are no
more than five. A writer that runs out returns `ErrServerWriteConflict`
(`FailedPrecondition`) to the caller.

### Across servers

On one server the check and the store run under `DocPushKey`, so the check
sees every write stored before. Another server may store a write between this
server's check and its store, or this server may read a stale head from its
document cache. Both are covered by `CreateChangeInfos`, which refuses a
write whose expected `server_seq` has moved with `ErrConflictOnUpdate` instead
of overwriting the changes stored there. `WriteAsServer` does not retry that
error: before that guarantee, a refused write could already have overwritten
a stored change, and a retry would store it twice. The caller gets the error,
and the document cache is cleared, so a retried request builds at the real
head.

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

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| A server write on a busy document keeps being refused | Only server writes refuse it; client and presence changes do not |
| A large document is rebuilt on every attempt | Rebuilds after the first read the snapshot cache the first build filled |
| Cross-server store races | `CreateChangeInfos` refuses a moved `server_seq` instead of overwriting |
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
| A fresh actor per server write | Adds a version vector entry per write to every client for good, and actor change queries read the system actor as "server" |
| Hold `DocPushKey` from build to store | Blocks every push to the document while a large cold document is built, and is per process, so it does not cover other servers |
| Refuse when the head moved at all | Refuses on every client or presence change in between, so writes on a live document fail |
| Push with `DisableGC` from the callers | Leaves the rule to each caller; the check in `pullPack` covers any server write |
| Migrate legacy system rows away | Needs a deploy step; ignoring them on read fixes GC without one |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.
