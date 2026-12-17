---
title: actor-change-query
target-version: 0.7.32
---

# Actor Change Query

## Problem

Apps that let AI agents edit shared documents need to answer "what did this
agent (or user) change in this document since a given point". Reviewers want a
list of the changes, the paths they touched, and a readable before/after diff.
Yjs v14 attribution is still a release candidate, and Liveblocks only
attributes whole versions, so a per-actor change query would be a real
difference for Yorkie.

The server already holds most of what this needs, but nothing exposes it:

- Every stored change carries its `actor_id`, and `changes` has a unique index
  on `(doc_id, project_id, actor_id, server_seq)`
  (`server/backend/database/mongo/indexes.go`). Its only reader,
  `FindLatestChangeInfoByActor`, has no production caller (#2295).
- `AdminService.ListChanges` pages a document's changes by `server_seq` only.
  It has no actor filter, computes each page as a seq range from `page_size`
  (`api/types/change_summary.go`), and always returns full operations.
- `ChangeInfo` has no timestamp (`server/backend/database/change_info.go`).
  Each change is inserted with an ObjectID `_id` the server node mints at
  insert time (see [Change Store Conflict](change-store-conflict.md)), which
  is the only per-change time.
- `server_seq` is only meaningful within an epoch. Compaction rebuilds the
  document as one change at `server_seq = 1` stamped with `InitialActorID`,
  purges the rest, increments `DocInfo.Epoch` and sets `compacted_at`
  (`CompactChangeInfos`; see [Document Epoch](document-epoch.md)). It runs on
  documents with at least 1000 changes (default) that are not attached or
  attaching. Per-actor history before the last compaction is gone, and later
  changes reuse the numbers 2, 3, ….
- Presence-only changes take a `server_seq` but the MongoDB backend does not
  store them; the memory backend does.
- An actor identifies a client key, not a person. Since #2120,
  `validateChangeActors` refuses a change stamped with another client's actor,
  but every session that activates with the same key shares the stable actor
  `DeriveActorID(project, clientKey)` (`api/types/actor.go`), and the auth
  webhook returns only `{allowed, reason}`, so the server never learns the end
  user. #2114 tracks binding an actor to the authenticated caller.
- `InitialActorID` covers several writers: admin `UpdateDocument`, revision
  restore, compaction, and changes from a client that skipped `SetActor`. So
  "system" is not one author.

### Goals

- List a document's changes filtered by one or more actors or client keys,
  forward or backward from an anchor, paginated, with cheap metadata only.
- Resolve each actor to the client key it belongs to, so an app that gives
  each agent a fixed key such as `agent:summarizer` and each person an opaque
  key it maps to the user can map changes to agents and people.
- Never return a silently shorter history: anchors carry an epoch, and a
  request whose epoch is gone fails.
- Later phase: per-change touched paths with before/after values, computed on
  the server.

Phase 1 alone tells a reviewer whether, when and how much an actor edited. What
it changed (paths and values) needs Phase 2.

### Non-Goals

- Reverting, accepting or rejecting an actor's changes. This needs actor
  binding (#2114) and a revert model that survives concurrent edits; see
  [Future Work](#future-work).
- Authenticated attribution. Results say which client key made a change, not
  which person did.
- Keeping per-actor history across compaction.
- Querying from browsers through `YorkieService`. This design is admin-only.
- Filtering by wall-clock time. Callers anchor on `(epoch, server_seq)`.

## Design

### Overview

```
reviewer backend ──(secret key)──▶ AdminService.ListChanges
                                     │  actor_ids / client_keys
                                     │  expected_epoch, previous_seq, is_forward
                                     ▼
                         epoch check against DocInfo.Epoch
                                     │
                         changes: (doc, project, actor, server_seq) index
                                     │  limit page_size + 1
                                     ▼
                         ChangeDigest[] + HistoryRange + next_seq
```

Phase 1 adds filters and a digest view to the existing `ListChanges`. Phase 2
adds a diff call that replays the document on the server.

### Phase 1: Filtered change digests

Extend the existing RPC. All new fields are optional, and a request that sets
none of them behaves exactly as today.

```proto
message ListChangesRequest {
  string document_key = 1;
  int64 previous_seq = 2;      // exclusive anchor; 0 = start (forward) or latest (backward)
  int32 page_size = 3;         // query path: default 100, cap 1000
  bool is_forward = 4;

  repeated bytes actor_ids = 5;                       // same encoding as ChangeID.actor_id
  repeated string client_keys = 6;                    // matched on the server; <= 100 filters in total
  google.protobuf.Int64Value expected_epoch = 7;      // fail if the document's epoch differs
  ChangeView view = 8;
}

// In admin.proto, its only user. UNSPECIFIED returns full changes, so
// existing callers keep today's response.
enum ChangeView {
  CHANGE_VIEW_UNSPECIFIED = 0;
  CHANGE_VIEW_FULL = 1;
  CHANGE_VIEW_DIGEST = 2;
}

message ListChangesResponse {
  repeated Change changes = 1;            // filled for UNSPECIFIED and FULL
  repeated ChangeDigest digests = 2;      // filled only for CHANGE_VIEW_DIGEST
  HistoryRange history = 3;              // set on every response
  int64 next_seq = 4;                     // anchor for the next page, 0 = no more
}

message ChangeDigest {
  int64 server_seq = 1;
  uint32 client_seq = 2;
  int64 lamport = 3;
  bytes actor_id = 4;
  string client_key = 5;       // empty when unknown or system
  bool system = 6;             // stamped InitialActorID
  bool compacted_base = 7;     // system change at server_seq 1 of a compacted document
  string message = 8;
  google.protobuf.Timestamp created_at = 9;
  map<string, int32> operation_counts = 10;  // keys: set, add, move, remove, edit, style,
                                             // increase, tree_edit, tree_style, array_set
}

message HistoryRange {
  int64 epoch = 1;
  int64 last_seq = 2;
  google.protobuf.Timestamp compacted_at = 3;  // unset if never compacted
}
```

**Anchors and epochs.** An anchor is `(epoch, server_seq)`. Every response
carries the document's current `history.epoch` and `last_seq`. When
`expected_epoch` is set and differs from `DocInfo.Epoch`, the server returns
`ErrHistoryCompacted` (`FailedPrecondition`, the same shape as
`ErrEpochMismatch`). The caller learns the new epoch from a request without
`expected_epoch`. The same check protects paging: a client passes the epoch of
the first page with every later page, so a compaction between pages fails
instead of mixing two numberings. On the query path the server also
re-reads the document after the query, bypassing the per-node document
cache, and fails the same way if a compaction (or a remove and recreate
under the same key) landed in between, so a query-path response never labels
new-epoch rows with the old epoch. On the legacy unfiltered path `history`
is best-effort.

**Paging.** With filters, `expected_epoch` or the digest view, a page is a
limit query, not a seq range: changes after (or before) `previous_seq`, sorted
by `server_seq`, `limit page_size + 1`. `next_seq` is the returned
`server_seq` farthest from `previous_seq` (the highest going forward, the
lowest going backward), or 0 when the extra row did not come back.
`page_size` defaults to 100 and is capped at 1000 in this mode. Without any of
these, today's range behavior is kept. The query is also bounded above by the `last_seq` the
response reports, so a change pushed after the document was read is not
returned under an older `last_seq`. The same bound keeps rows that a running
compaction has not purged yet (they keep their old, larger `server_seq`) out
of a new-epoch response; only the old record at `server_seq = 1` can show
for the instant between compaction's claim and its replacement write.

**Filters.**

- `actor_ids` match `changes.actor_id` directly through the actor index.
- `client_keys` are matched without a new index on `clients`. For each key the
  server computes the stable actor `DeriveActorID(project, key)`. Session
  actors (the Go SDK and older JS SDKs stamp the session ID) are found the
  other way round: the server takes the distinct actor IDs among the
  document's changes (a distinct scan on the actor index), looks each one up
  in `clients` by `(project_id, _id)`, which is the shard key, and keeps those
  whose `key` matches. IDs with no row are stable actors or deleted clients.
  These lookups skip the client cache so they do not evict entries push and
  pull use.
- Client keys must be non-empty (`ErrInvalidChangeFilter`,
  `InvalidArgument`); an empty key would match every actor without a client
  row.
- A request takes at most 100 actor IDs and client keys together
  (`ErrTooManyChangeFilters`, `InvalidArgument`). A client-key filter on a
  document with more than 1000 distinct actors fails with
  `ErrTooManyActorsToResolve` (`FailedPrecondition`); actor-ID filters still
  work there. A batched client lookup can lift this cap later.
- Presence-only changes are skipped on the query path, in both views, so both
  backends return the same pages (MongoDB never stores them).

**Client keys in results.** For the actors in a page (at most `page_size`
distinct values) the server fills `client_key` from a per-request cache:
session actors by `(project_id, _id)` lookup, stable actors by matching the
requested `client_keys`. A stable actor that was not requested cannot be
reversed (it is a SHA-256 digest) and returns an empty `client_key`; callers
that need keys pass them as filters.

**Time.** `created_at` is the ObjectID timestamp (second precision), minted
by the server node that stored the change. Across nodes it follows each
node's clock, so it can disagree with `server_seq` order by their skew. The
compacted base change keeps the `_id` of the record it replaced, so for it the
server reports `DocInfo.CompactedAt` instead. `compacted_base` is inferred as
"system change at seq 1 of a compacted document"; a system change written to
seq 1 after a compaction that left no changes (e.g. a revision restore) is
flagged too.

**Auth.** Unchanged: the Member role, or a project secret key, which counts as
Admin. This is the first admin RPC that returns client keys, so Members can
now see which keys edited a document. Keys for people should be opaque
random values the app maps to users, never derived from user IDs or emails:
anyone who can guess a key can activate a client with it and be counted as
that user, and Members would otherwise read personal data from the keys.

### Agent review flow

1. Before the agent runs, the reviewer backend calls `ListChanges(document_key,
   page_size = 1, view = DIGEST)` and stores the anchor
   `(history.epoch, history.last_seq)`. A revision taken before the run works
   as the anchor too: `(RevisionSummary.epoch, RevisionSummary.server_seq)`,
   but only when it was taken right before this run (an older revision would
   also pull in the agent's earlier edits) and `server_seq > 0`. Revisions created before v0.7.32 read
   `(0, 0)`, which on a never-compacted document would list the whole
   history; use the backend anchor for them instead.
2. The agent edits with its own client key, e.g. `agent:summarizer`.
3. Afterwards the backend calls `ListChanges(document_key, previous_seq =
   anchor.seq, is_forward = true, expected_epoch = anchor.epoch, client_keys =
   ["agent:summarizer"], view = DIGEST)` and pages with `next_seq`.
4. To see what else happened in the window, it repeats step 3 without
   `client_keys`. Changes with `system = true` inside the window were made by
   the server or by a client without an actor; they are unreviewed, not
   authorless.
5. If step 3 fails with `ErrHistoryCompacted`, the window cannot be reviewed
   from history. Apps that need guaranteed review keep the document attached
   during the run (compaction skips attached documents) or snapshot it with a
   revision first.

### SDK and tooling surface

- Go admin client: `ListChangeDigests(project, doc, ListChangeDigestsOptions)`
  returning a `ChangeDigestPage`, digest view only.
- CLI: `yorkie document changes <project> <doc> --client-key
  agent:summarizer --previous-seq 120 --forward --epoch 3`, always in the
  digest view.
- Dashboard: an actor filter on the document history view, using the digest
  view so large documents stay cheap.
- Docs: agents that run server-side may use a fixed, app-controlled key per
  agent, such as `agent:<name>`. Keys for people must be opaque random values
  the app maps to users; the JS SDK docs warn against deriving keys from user
  IDs. State that a key identifies whoever activated with it.

### Phase 2: Change diff

```proto
rpc GetChangeDiff(GetChangeDiffRequest) returns (GetChangeDiffResponse);

message GetChangeDiffRequest {
  string document_key = 1;
  int64 epoch = 2;                  // required; ErrHistoryCompacted on mismatch
  int64 from_seq = 3;               // exclusive
  int64 to_seq = 4;                 // inclusive; range capped (e.g. 1000)
  repeated bytes actor_ids = 5;
  repeated string client_keys = 6;
}

message GetChangeDiffResponse {
  repeated ChangeDiff changes = 1;
  HistoryRange history = 2;
}

message ChangeDiff {
  ChangeDigest digest = 1;
  repeated PathChange paths = 2;
}

message PathChange {
  string path = 1;                  // e.g. "$.todos.3.title"
  PathChangeKind kind = 2;          // SET | REMOVE | INSERT | EDIT | STYLE | MOVE | INCREASE
  string before = 3;                // YSON, empty when absent
  string after = 4;                 // YSON, empty when absent
}
```

The server builds the document at `from_seq` with
`BuildInternalDocForServerSeq`, which does not GC, then replays changes up to
`to_seq`. For each change by a selected actor it records the touched elements'
values just before and just after that change. Diffing per change keeps other
actors' interleaved edits out of the result. Readable text and tree diffs are
computed from the before/after values, not from operations.

This needs a Go port of `createPath` (TimeTicket to JSON path), which exists
only in the JS SDK today; Go operations do not build paths or `OpInfo`. A
stored snapshot written by an older server may already be GC'd, so a build
starting from one can lack tombstones; the diff then reports the removed value
as unknown instead of failing.

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| Anyone who activates with the agent's key is counted as the agent, and a person using that key hides their edits from review | Document that a key identifies whoever used it; recommend issuing agent keys only to the agent runtime; keep revert out of scope until #2114 binds actors to callers |
| Compaction renumbers `server_seq` and erases per-actor history | Anchors carry an epoch; `ErrHistoryCompacted` on mismatch, including between pages |
| #2295 removes `FindLatestChangeInfoByActor` and the actor index looks unused | Make `ListChanges` the index's reader before #2295 lands, and note in #2295 that the index must stay |
| Many session rows per key for agents that reactivate on every run | Resolve keys from the document's distinct actors and look clients up by shard key, so cost follows actors on the document, not sessions in the project |
| Unbounded filters or a document with very many actors make one request expensive | At most 100 filters per request; client-key resolution refuses documents with more than 1000 distinct actors; lookups skip the client cache |
| Documents that stay attached are never compacted, so ranges can be long | Limit-based paging with a capped `page_size`; the digest view decodes operations only to count them; the diff range is capped |
| Replaying large documents for diffs is expensive | Diff is a separate call with a range cap; cache builds by `server_seq` later if needed |
| Presence-only changes differ between backends | Skip them on the query path |

### Design Decisions

| Decision | Reason |
|----------|--------|
| Extend `ListChanges` instead of adding an RPC | Same auth and handler; old requests are unchanged; each view fills exactly one result field |
| Anchor on `(epoch, server_seq)` | `server_seq` restarts after compaction; a seq-only bound check could never detect it |
| Limit-based paging with `next_seq` = last returned seq | A filtered page cannot be computed from seq arithmetic, and presence-only changes leave gaps in stored seqs |
| Resolve client keys from the document's actors | No new index on `clients`, whose shard key is `(project_id, _id)` |
| Actor IDs as `bytes` | Matches `ChangeID.actor_id`; the CLI converts hex |
| `ChangeView` with `UNSPECIFIED = 0` treated as full | Follows the `_UNSPECIFIED` convention of newer enums while keeping old callers on the full view; changing the zero value later would break the wire format |
| Time from the ObjectID instead of a new `created_at` | No schema change or backfill; second precision is enough for review |
| Backend anchor from `ListChanges` as the default | Works with only a secret key, which cannot create revisions; a revision is the alternative anchor when one already marks the start |
| Diff computed on the server by replay | Only the server has the full log and builds at any `server_seq`; a client only sees state since it attached |
| Diff per change from before/after values | Avoids porting `OpInfo` exactly and keeps concurrent edits by others out of the actor's diff |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| A separate `ListActorChanges` RPC | Duplicates auth, paging and handler code for one filter |
| Indexes on `clients.key` and `clients.stable_actor_id` | Non-shard-key indexes on a high-churn collection; the reverse lookup from the document's actors is bounded by the document instead |
| New `YorkieService` RPC gated by an auth webhook method | Exposes edit history to browsers on key-level attribution; needs per-document permission design first |
| Materialized `actor_activity` collection kept across compaction | Extra write on every push and a new schema before anyone has asked for history older than compaction |
| Client-side diff from document events | A client only sees changes since it attached, and `OpInfo` has no before-value |
| Attribution stored inside the document (Yjs v13 `PermanentUserData` style) | Written by clients, so it is spoofable and grows the document |
| Revert by op-ID ranges | Yjs #843 shows reject by ranges reviving text a collaborator deleted concurrently |

## Future Work

- **Actor binding (#2114).** Let the auth webhook return a subject and record
  `actor → subject` on the server, so attribution names a user and one user can
  own many actors.
- **Revert as a forward change, after #2114.** Preview first, then push the
  inverse of the selected changes as a new change by the reviewer, the way
  revision restore pushes a change. Start with Object, Array (without set after
  move) and Text, report conflicting paths instead of overwriting later edits,
  and keep Tree out until yorkie-js-sdk#1418, #1420 and #1429 are closed. Never
  apply part of one actor's changes out of order.
- **Revision anchors (implemented).** Each revision records the
  `(epoch, server_seq)` its snapshot was taken at as
  `RevisionSummary.epoch/server_seq`, so `ListChanges` from that anchor lists
  the changes since revision R; revisions created before v0.7.32 carry 0.
- **Browser access.** A webhook-gated read for in-editor attribution, after
  per-document permissions are designed.

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.
