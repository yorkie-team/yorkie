# Lessons: Cover a loaded snapshot's content in its version vector

**Created**: 2026-12-18

## The snapshot cache hides bugs in stored rows

The first integration run passed with the empty row in place: the editor's
attach was served from the cached document, which was built from the changes
and had a complete vector. The bug needs a cache miss (restart, another node,
eviction). Tests of what a stored row carries have to drop the cache first.

## "No row" is not "opted out"

The optimisation read the absence of a `versionvectors` row as "every client
opted out". Rows also vanish on detach and are never written by server-side
writes, so the absent row was mostly "nobody is attached right now". A
negative signal from a table that several paths clear says little about why
it is empty.

## A stored vector is causal context, not GC state

The snapshot vector looked like GC bookkeeping, so dropping it seemed safe when
no GC consumer existed. It is also what every client attaching from the
snapshot believes it has seen, and deletions are filtered by that belief.

## Asynchronous snapshots make "nobody attached" racy in tests

`storeSnapshot` runs after the response, so with a detaching visitor the row
was present or absent depending on timing. Making the visitor opt out of GC
removes the row for good and makes the test deterministic.

## Fix the read before touching the write

The first version also stored `doc.VersionVector()` in every row. Review
pointed out that this undid a size bound (opt-out, high-fan-out rows sit next
to an inline body of up to 12 MB, under the 16 MB BSON limit), and that the
read repair alone already made the empty row safe. When a repair on read
covers every row, a write-side change needs its own reason. Here it only
tightened GC for actors with no tickets left.
