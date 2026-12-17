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
before anything is stored, until `fix-change-store-overwrite` lands.

## Container name collision

`yorkie-it-mongo-a` already existed (exited, created 2026-12-13, bound to
27018) from another session. The integration run used
`yorkie-it-mongo-a-1218` on 27051 instead and removed only that.

## Self review

Not run in this session (no reviewer launched); the PR body lists it as
pending.
