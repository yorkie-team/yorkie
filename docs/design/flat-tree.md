---
title: flat-tree
target-version: unreleased
---

# FlatTree (Tree v3)

## Summary

A FlatTree keeps a tree document as one line of tokens in an
`RGATreeSplit`: characters, element markers and ghosts. The tree is a view
read from the live tokens. It has the public API of `Tree` and is a separate
element type that lives beside `Tree` in a document. The Go SDK
(`pkg/document/crdt/flat_*.go`, `pkg/document/json/flat_*.go`,
`api/converter/flat_tree.go`) and the JS SDK
(`packages/sdk/src/document/crdt/flat_*.ts`) behave and encode the same; the
shared vectors under `testdata/` and the Go↔JS cross fixtures hold them to it.

## Problem

`Tree` is a tree of CRDT nodes. A split, a merge and a move each change the
node structure, and every pair of them running at the same time needs its
own convergence rule (see [concurrent-merge-split.md](concurrent-merge-split.md)
and [tree-content-identity.md](tree-content-identity.md)). Every new rule is
a new pair to check.

A sequence CRDT has one rule for everything: tokens are inserted and removed
by identity, and replicas that have the same changes have the same line. If
the structure of the tree is written into the line, a split or a merge is an
insertion or a removal of a marker, and concurrent structure edits converge
the way concurrent text edits do.

### Goals

- Convergence of concurrent structure edits (split, merge, wrap, lists,
  tables) by construction, from the token line alone.
- The API of `Tree`: `Edit`, `EditBulk`, `EditByPath`, `EditBulkByPath`,
  `Style`, `RemoveStyle`, `StyleByPath`, `RemoveStyleByPath`, `Len`,
  `PathToIndex`, `IndexToPath`, `ToXML`, and Tree change events.
- Undo and redo that bring back the same tokens (identity), before and after
  garbage collection.
- The same behavior and encoding in the Go and JS SDKs.

### Non-Goals

- Replacing `Tree` or migrating documents from it.
- Table merged cells (deferred, see Known Limitations).
- Marks of the tree node rules: they are kept and encoded, not read.

## Design

### Token line

The value of an `RGATreeSplit` node is `FlatTokens`: a run of tokens from
one insertion, the scoped marker the run was inserted in (`Scope`, nil: none;
the run lives only while that marker does) and whether GC turned it into a
ghost (`Ghost`). A token is one of:

- a character (one Unicode code point);
- a `FlatMarker`, the opening of a node: `Type`, a stored level, attributes
  (one LWW register per key, in the order first written), `ColKey` (a table
  cell's column), `Materialized` (the anchor of a virtual node it made real),
  `DeepenEnd`, `SplitOf` and `Pending` (below);
- a ghost character (see Ghost purge).

The view reads the live tokens as a `Tree`: a marker of type `text` opens a
text node, any other marker an element, and a node closes before the first
later marker whose level is not greater than its own. A character with no
open text node gets a virtual text node. The view never reads tombstones.

### Levels and deepening

A marker's level in the tree is its stored level plus the deepening it lies
in. A marker made for a node the view showed as virtual (a paragraph around
text typed at the root, an item around a pasted paragraph) goes in at the
level the view gave that node, which can be the level of a real marker inside
it. Instead of rewriting the markers inside, the new marker carries the
extent it deepens: every token after it up to and including `DeepenEnd` is
one level deeper (`flat_deepen.go`).

- A token's level is its stored level plus the number of identities of
  deepening markers, live or removed, whose extent holds it. Two markers made
  for one virtual node deepen once.
- A change writes a marker at the level it wants less the deepening at the
  place it goes in, so a change that knows a deepening marker is not deepened
  twice by it, and a concurrent change is deepened with what it wrote into.
- The extent is an RGA range: it holds what a concurrent change inserts
  inside it, and a removed `DeepenEnd` keeps its place.
- A removed deepening marker still deepens, so a merge that removes it joins
  the content to the node before at the right level. An undo does not remove
  such a marker (`FlatTreeEdit.SetLasting`).
- Nothing decided when an operation is applied reads a level, since levels
  depend on which deepening markers have arrived.

### Identity

- Every token is named by its `RGATreeSplitNodeID` (insertion ticket and
  offset); splits of a node keep the ids of its pieces.
- Markers made for the same virtual node are one node: their identity is
  type, level, anchor and column (`FlatMarker.identity`), so concurrent edits
  that make the same virtual node real make it once.
- A marker a split copied names the first marker of the element it is a
  piece of (`SplitOf`), where its own stored level and type do not tell.
- An undo or redo of an edit names what it revives and removes again by
  identity (`FlatRestoreSpan`: insertion ticket and offsets). Spans are
  validated before anything changes: their identities must be causally known
  to the change, and a span's tokens must be of the kinds of the tokens
  they name, a character for a character or a ghost character and a marker
  for a marker, and they must name only what pieces cover (`ValidateRestore`),
  so a span gives back every character of a ghost it covers and makes up
  nothing: a FlatTree never unlinks a piece, so what none covers was never
  there. A token keeps its kind through GC and every piece stays, so every
  replica answers alike; a replayed edit refused there is a no-op on every
  replica rather than an error, as the push path, which has no document,
  cannot check it and a stored change must still replay. A local undo or
  redo reports the refusal. A restore applies whole or not at all. Past that
  check only a broken invariant can fail; such a failure comes back with
  what was done before it, which the caller accounts before it reports the
  error (an internal error, never the refusal of a bad span).

### View schema stored in the element

The view schema is part of the element: `rules`, tree node rules in the
format of a project schema's `yorkie.Tree` rules (`node_type`, `content`,
`marks`, `group`) plus `table_role` and `scoped`. They are encoded with the
element and its creating operation, and every replica derives the same
`FlatSchema` from them (`NewFlatSchema`): what each type accepts, atomic and
default types, scoped containers and the grid roles. The view is corrected
with it: what a parent cannot take is wrapped in virtual nodes.

Content expressions are parsed by `pkg/schema/contentexpr`, on the server's
decode path too, so the parser bounds its input: at most `MaxLength` (4096)
bytes and `MaxDepth` (64) nested parentheses, else `ErrInvalidExpression`
(`ErrInvalidFlatTreeRules` from the converter). The shared vectors in
`testdata/flat_rules.json` pin the derivation and both bounds for the two
SDKs.

### Block index

The view is kept by top-level block, so a change rebuilds only the blocks it
touched (`flat_index.go`). A block is the run from a block-start marker (level
1 or less in the tree, not made for a virtual node) to the next one, and keeps
the deepening extents open at its start so it builds alone. A change records
the ids it touched; the next view rebuilds the blocks they fall in and stops
at a kept block whose first token, unit and deepening state are the ones it
had. A characters-only edit patches its one text node (`flat_patch.go`), and
a change inside a table rebuilds only its rows (`flat_rows.go`). A view the
index cannot keep is built in one pass. Check mode (`FLAT_VIEW_CHECK=1`)
compares every kept view with one built from scratch.

### Ghost purge and the ledger join

GC does not unlink a removed run of a FlatTree. It keeps it in place as a
ghost (`RGATreeSplit.SetGhostPurge`): identity, place, removal ledger and
the mutable parts stay, the characters become ghost tokens. An undo after GC
revives it where an unpurged replica has its tombstone, and positions
anchored on it still resolve. A restore refills the ghost from the span's
characters; the refill is checked first and is atomic. A value that cannot
be a ghost is unlinked as before.

Two adjacent ghosts of one insertion, each removed by a single deletion of
the same actor and with no cancel, are joined, keeping the later ticket
(`canJoinLedger`, `joinLedger`). A replica that purged both and one that
loaded a snapshot taken between record a different ticket for the first
piece, so their snapshots differ until the cancels of an undo are pruned.
Both tickets were known everywhere before either purge, so no change can tell
them apart: view, `DocSize` and later edits are the same, and the snapshots
are equal after the prune (`TestFlatTreeGhostJoinLedger`, Go and JS).

On the wire a run is `FlatTreeTokens`: a string of characters, a count of
ghost characters, or a marker. A count is not trusted: the decoder counts the
tokens a message would make before it allocates any. Only a ghost count asks
for tokens the message pays no bytes for; a character or marker takes bytes
of the message. So a token run (an edit's content, a restore span, the nodes
of one tree) holds at most `MaxFlatTreeTokens` (2^24) tokens, and one message
holds at most as many ghost characters across all its runs: a change pack
shares one budget with its snapshot (`Pack.FlatGhosts`), an operation list
and a snapshot have one each, so trees each under it cannot add up past it.
The decoder refuses ghosts in edit
content and restore spans (a restore span must also hold exactly its
offsets), and refuses a ghost in a live snapshot node.

### Size accounting

`DataSize` counts the live nodes and the ghosts (a ghost stays until an undo
revives it, so it is live), the rules (their strings in UTF-16, 2 bytes a
unit, and one byte when scoped) and the element's tickets. A marker counts
its type, attributes and column in UTF-16 plus a ticket per attribute and per
id it holds; a pending range counts its writes and tickets. A removed node
that is not a ghost counts in GC. A style write resizes the markers it
writes in place and reports how much they grew, in live and in GC; a range
write is registered as a GC pair with a GC-only size, and its purge shrinks
the marker. The size a snapshot rebuilds equals the size kept change by
change.

### Range style writes

A style with a `last` is a range write: it writes its marker and every piece
of that element up to `last`. The pieces are the markers of its type between
the marker and `last` that `pieceOf` accepts: their elements (`elementOf`,
through `SplitOf`) have the same stored level, or were made for the same
virtual node. Removed markers are written too, since an undo may bring them
back. The write is kept on its marker as a `FlatPendingRange` until every
replica knows it (a `FlatStyleRegion` GC pair), and a run inserted by a
change that did not know it gets it when its markers fall in the range
(`applyPending`). Which markers get the write depends only on positions,
types, stored levels and `SplitOf`, never on levels in the tree.

The undo of a range write puts back each marker as it was. `SetAttrs`
reports what the write replaced on each marker it changed, and the reverse
keeps that with the write's ticket, locally (`FlatStyleUndo`, not encoded).
The undo expands it (`ExpandUndo`, run by `executeUndoRedo` before tickets
are issued) by walking the pieces in the range now, in token order, the start
marker first: a marker the write changed gets back what it replaced, whatever
it holds now, as `Tree`'s undo writes back what it recorded; any other piece
(a copy a later split made of a marker that held the write) gets the previous
value of the last changed marker before it, for each key that still holds the
write's ticket, and keeps a value another write set since. Each piece that
gets something gets it as a range write of its own up to the next piece (the
last one up to the original `last`), so a copy a concurrent split makes of
the piece gets it through the pending range, as it got the style; a piece
that gets nothing still bounds the write before it, so its copies keep their
values. Each of these is a range write, so its reverse expands the same way
and the redo is symmetric. The encoding is unchanged: the undo sends ordinary
range writes.

### Change events

A FlatTree operation speaks of tokens, so its Tree events are found by
comparing the view before and after it: fine candidates (text, nodes, split,
merge, style, range edits) in the smallest window, else the changed top-level
blocks replaced (`FlatTreeChanges` in Go, used by the conformance judges;
`flatViewChanges` in JS, which emits them). The changes apply one after
another, as a binding applies them. The JS SDK gives each change the paths of
the tree the changes before it left: the view before the operation while only
styles came before it, else that view read as a plain tree with the changes
so far applied; fine changes that cannot be located are replaced by the block
fallback, and should that not be located either, by one event replacing the
whole content, with a warning logged. Go computes no paths.

### YSON and public API

A FlatTree is written in YSON as
`FlatTree({"root":<root as in Tree(...)>,"rules":[<rule>,...]})`, the rules
left out when the tree has none; a rule is the JSON of a tree node rule plus
`table_role` and `scoped` when set. In Go it is made with
`json.Object.SetNewFlatTree` (`SetNewFlatTreeWithOptions` for rules) and read
with `GetFlatTree`; in JS with `new FlatTree(root, { rules })`. Its methods
are those of `Tree`.

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| Go and JS drift apart | Shared vectors (`flat_rules.json`), Go↔JS cross fixtures, the test space run in both engines with judgments, XML and views compared, and the events of the JS run checked against Go's `FlatTreeChanges` |
| A crafted message makes the server allocate or recurse without bound | Tokens counted before allocation; ghost characters, which cost no bytes, under one `MaxFlatTreeTokens` budget per message (a pack with its snapshot); content expressions bounded in depth and length |
| A restore half applied leaves replicas apart | Restore spans validated in full before anything changes; a failure past that, only from a broken invariant, still accounts what was done |
| The kept view goes wrong after a change | Check mode compares every kept view with a whole rebuild; the test space runs with it on |

### Design Decisions

| Decision | Reason |
|----------|--------|
| One token line, the tree as a view | Concurrent structure edits converge as sequence edits do |
| Deepening extents instead of rewriting levels | A concurrent change keeps the levels it wrote from |
| Ghost purge instead of unlinking | An undo after GC revives tokens in place, by identity |
| Range writes pending until known everywhere | Pieces split off concurrently get the write on every replica, whatever arrived first |
| Range-style undo expanded locally into one range write per piece | One range write cannot give each piece its own previous value, and a plain write misses a copy split off concurrently; no wire change |
| A project schema's `yorkie.Tree` field accepts a FlatTree by type only, content not validated against the tree node rules (Go `pkg/schema/ruleset_validator.go`, JS `ruleset_validator.ts`) | Decided on 2026-12-07; the FlatTree's own rules correct its view |

### Known Limitations

- Table merged cells are deferred: the row rebuild gives up on them and the
  view does not model spans.
- A column insert concurrent with a row insert at the same token may misorder
  the columns of the new row.
- The undo of a range style gives a marker inserted concurrently between two
  pieces (a pasted paragraph, not a split copy) the previous value of the
  piece before it, as the style gave it the style's value.
- The ghost budget is per message, so a document whose FlatTrees together
  hold more than 2^24 ghost characters cannot be loaded from a snapshot,
  though each change that built it passed: a ghost stays until an undo
  revives it, so they add up as purged text does.
- One tree still holds at most 2^24 tokens, characters included, as before.
- Only the kinds of a restore span's tokens are checked, as a ghost has
  nothing else to check them against: a ghost refills from the span's
  characters while a replica that still holds the tombstone keeps its own,
  so a forged span with other characters of the same kinds leaves the two
  with different text. An honest client sends what it removed.
- Found before this work and left as they were: `findRestoreAnchor`'s
  fallback split, which anchors a recreated fragment by position, drops the
  size that split adds; only `Text` recreates (a FlatTree refuses a range
  no piece covers).
  Go's `Text` restore that fails past its check returns the error without
  accounting what it did, where the JS SDK accounts it.
- In the JS SDK, the paths of a change that follows a structural change in
  the same event are read from a tree with adjacent text joined; where the
  view keeps two text nodes side by side in mixed content, the count of
  siblings can differ from what the view would say.

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| Keep fixing `Tree`'s node CRDT pair by pair | Every new operation adds pairs to prove |
| Rewrite the levels of the markers inside a materialized node | A concurrent change writes from the old levels and lands one level off |
| Unlink purged runs as `Text` does | An undo after GC could not revive the tokens where other replicas have them |
| Write a range style per marker when it runs | Misses the pieces a concurrent change splits off |
| Undo a range style with one range write | Gave every piece the start marker's previous value |
| Undo a range style with one plain write per marker | A copy split off concurrently with the undo kept the style, and the redo was no range |
| Encode the per-marker reverse in a new operation | Needs a proto change; a range write per piece says the same |

## Tasks

- [20261207-flat-tree-todo.md](../tasks/active/20261207-flat-tree-todo.md)
- [20261207-flat-tree-lessons.md](../tasks/active/20261207-flat-tree-lessons.md)
