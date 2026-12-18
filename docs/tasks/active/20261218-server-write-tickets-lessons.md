# Server writes: duplicate tickets and a GC-pinning version vector — lessons

**Created**: 2026-12-18

## A stale `docInfo` reproduces the race without goroutines

`UpdateDocument` builds at the `docInfo` it is given. Calling it twice with
copies of one `docInfo` is exactly what two RPCs under the shared read lock do,
and it fails every run. The goroutine test (`TestConcurrentServerWrites`)
covers the restore path and `-race`, but it only caught the bug in two of
three runs without the head check.

## Refuse on what collides, not on any head move

The first idea was to refuse a server write whenever the head moved between
build and store. Client and presence changes move the head all the time on a
live document, and they cannot collide with a server write: they carry other
actors. Only another system-actor change can share the lamport, so the check
reads the changes in between and refuses only on one of those.

## Bound retries by the number of writers

A refusal means another server write was stored, and each other writer is
stored once, so a writer is refused at most once per concurrent writer. Four
writers in the test against five attempts cannot flake.

## Retrying a store conflict is not safe yet

`ErrConflictOnUpdate` from `CreateChangeInfos` would also be worth a rebuild,
but on MongoDB the change upserts run before the conditional document update,
so a refused write may already have overwritten a stored change. Retrying would
store the write twice. `WriteAsServer` retries only its own refusal, which runs
before anything is stored, until #2464 lands.

## Review: a push-only reply hides an epoch mismatch

An independent review found that a compaction between build and push dropped
a server write silently: `pushPack` discards stale-epoch changes and leaves
the error to `preparePack`, whose push-only branch returns before its epoch
check, so `PushPull` returned nil. The head check had been written to skip
the epoch-mismatch case, which hid it. A server write from an old epoch is
now refused with `ErrServerWriteConflict` and rebuilt.
`TestServerWriteAcrossCompaction` compacts inside the edit callback, once, so
it is deterministic: 1 attempt and `{"base":0}` before, 2 attempts and
`{"base":0,"kept":1}` after. Lesson: when a new path reuses a pipeline built
for another caller (push-only for the system client), check which of the
pipeline's error paths that caller actually reaches.

## Review: taking the system row out also took a protection away

CodeRabbit (#2465) found that a restore built at head H names root members by
ticket, and nothing kept the min version vector below a client removal made
after H while the restore was in flight. The stale system row used to do that
by accident, but only after a first server write; the first one was already
exposed. `TestServerWriteAfterCollectedRemoval` removes a root member, syncs
until the client collected it, then stores the restore: before the fix the
client's next sync failed with "DeleteByCreatedAt ...: child not found".
The fix refuses the write when a change in between may have removed a node
it names (root-level operations for a restore, nothing for an admin update,
any operation otherwise). A transient row was rejected because MongoDB caches
rows per server and admin writes may run on a non-owner. Lesson: when removing
something that looks like a leak, ask what it was accidentally protecting.

## Review: refuse on what was removed, not on where

The first named-node check refused a restore on any root-level operation in
between. The client-facing RestoreRevision RPC needs an attached client, so a
restore runs on documents clients are editing; if they keep setting a root key
such as a title, every rebuild was refused and the restore failed after five
attempts. Two changes fixed it: the check now compares the in-between
`Remove` targets and `Set` keys with the members the restore removes, and the
restore no longer removes members the revision sets anyway, since the `Set`
replaces them. `TestRestoreUnderRootWrites` failed on fa0d4fda and passes in
one attempt; `TestRestoreRebuildsWhenNamedMemberReplaced` still rebuilds.

## Review: merge order follows the snapshot fix

Taking the system row out leaves more documents without any row, so their
snapshots store an empty vector and lose Text and Tree deletions on a cache
miss until #2466 repairs reads. The earlier claim that this PR could merge
first in any order was wrong: it must follow #2466.

It must follow #2464 too. Across servers the head check can read a stale
cached head and pass, and only #2464's refusal of a moved `server_seq` keeps
the write from overwriting changes stored after it. The order is #2466, then
#2464, then this PR.

## Container name collision

`yorkie-it-mongo-a` already existed (exited, created 2026-12-13, bound to
27018) from another session. The integration run used
`yorkie-it-mongo-a-1218` on 27051 instead and removed only that.

## Self review

Not run in this session (no reviewer launched); the PR body lists it as
pending.
