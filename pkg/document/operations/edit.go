/*
 * Copyright 2020 The Yorkie Authors. All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package operations

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// Edit is an operation representing editing Text. Most of the same as
// Edit, but with additional style properties, attributes.
type Edit struct {
	// parentCreatedAt is the creation time of the Text that executes
	// Edit.
	parentCreatedAt *time.Ticket

	// from represents the start point of the editing range.
	from *crdt.RGATreeSplitNodePos

	// to represents the end point of the editing range.
	to *crdt.RGATreeSplitNodePos

	// content is the content of text added when editing.
	content string

	// attributes represents the text style.
	attributes map[string]string

	// executedAt is the time the operation was executed.
	executedAt *time.Ticket

	// isUndoOp marks this Edit as a reverse operation produced by Execute
	// rather than by a user edit. It is local-only state (never on the wire):
	// a reverse's positions were recorded against an older split chain, so
	// they are refined onto the current one before it executes.
	isUndoOp bool

	// restoreSpans carries the removed content tagged with its original
	// character identities, letting the server revive or re-remove it
	// under those identities on the client's instruction. Empty for
	// ordinary edits.
	restoreSpans []*crdt.RestoreSpan

	// restoreMode selects the identity-preserving path (restore vs
	// retombstone). RestoreModeNone for ordinary edits.
	restoreMode crdt.RestoreMode

	// retombstoneSpans is the companion span set for an identity-preserving
	// reverse op: restoreSpans is content the reversed edit removed (to
	// revive), retombstoneSpans is content it inserted (to re-remove). Both
	// are addressed by original identity so a revived neighbor keeps its
	// relative order across chained undo/redo. restoreMode selects direction.
	retombstoneSpans []*crdt.RestoreSpan

	// historyFrom and historyTo keep the head-normalized positions a stacked
	// identity reverse was built with. Local-only, like isUndoOp. A run on
	// the issuer overwrites from/to with node-relative anchors for the wire
	// (Text.RestoreAnchorPos), and the same op runs again on the document
	// root after the clone, so the positions are copied on the first run.
	historyFrom, historyTo *crdt.RGATreeSplitNodePos
}

// NewEdit creates a new instance of Edit.
func NewEdit(
	parentCreatedAt *time.Ticket,
	from *crdt.RGATreeSplitNodePos,
	to *crdt.RGATreeSplitNodePos,
	content string,
	attributes map[string]string,
	executedAt *time.Ticket,
) *Edit {
	return &Edit{
		parentCreatedAt: parentCreatedAt,
		from:            from,
		to:              to,
		content:         content,
		attributes:      attributes,
		executedAt:      executedAt,
		restoreMode:     crdt.RestoreModeNone,
	}
}

// NewRestoreEdit creates an Edit that revives (RestoreModeRestore) or
// re-removes (RestoreModeRetombstone) content under its original node
// identities, carried in spans. Restore edits have no content or
// attributes of their own; the spans describe what to re-establish.
func NewRestoreEdit(
	parentCreatedAt *time.Ticket,
	from *crdt.RGATreeSplitNodePos,
	to *crdt.RGATreeSplitNodePos,
	executedAt *time.Ticket,
	restoreSpans []*crdt.RestoreSpan,
	restoreMode crdt.RestoreMode,
	retombstoneSpans []*crdt.RestoreSpan,
) *Edit {
	return &Edit{
		parentCreatedAt:  parentCreatedAt,
		from:             from,
		to:               to,
		executedAt:       executedAt,
		restoreSpans:     restoreSpans,
		restoreMode:      restoreMode,
		retombstoneSpans: retombstoneSpans,
	}
}

// Execute executes this operation on the given document(`root`).
func (e *Edit) Execute(root *crdt.Root, source OpSource, versionVector time.VersionVector) (ExecutionResult, error) {
	parent := root.FindByCreatedAt(e.parentCreatedAt)

	switch obj := parent.(type) {
	case *crdt.Text:
		// Restore/retombstone spans carry client-supplied node identities
		// (createdAt) that the server materializes into authoritative state.
		// Reject any identity the acting change could not causally have
		// observed, so a client cannot forge a node under another actor's
		// clock or advance it. See validateRestoreIdentities.
		if err := validateRestoreIdentities(e.restoreSpans, versionVector); err != nil {
			return ExecutionResult{}, err
		}
		if err := validateRestoreIdentities(e.retombstoneSpans, versionVector); err != nil {
			return ExecutionResult{}, err
		}

		// The identity-preserving path is selected by the mode, not by the
		// spans being non-empty: a reverse whose span sets both came out empty
		// (nothing was left to re-remove, nothing to revive) is still an
		// identity op and must run as a no-op here. Falling through to the
		// positional path below would read its from/to as an ordinary edit
		// range and delete it.
		if e.restoreMode != crdt.RestoreModeNone {
			return e.executeRestore(root, obj, source, versionVector)
		}

		if e.isUndoOp {
			if res, done, err := e.prepareUndo(obj, source); done {
				return res, err
			}
		}

		_, pairs, diff, removedValues, removedSpans, err := obj.Edit(
			e.from, e.to, e.content, e.attributes, e.executedAt, versionVector)
		for _, pair := range pairs {
			root.RegisterGCPair(pair)
		}
		root.Acc(diff)
		if err != nil {
			return ExecutionResult{}, err
		}

		// JS builds this path's OpInfos from the change list text.edit
		// returns (edit_operation.ts:247), which carries one entry per
		// inserted run (rga_tree_split.ts:665, `if (value)`) and one per
		// contiguous span of live nodes the edit deleted (rga_tree_split.ts:
		// 1564, `fromIdx < toIdx`). An edit that inserts nothing and finds
		// nothing live to delete produces an empty list, so JS treats it as
		// having changed nothing observable -- it neither clears the redo
		// stack nor propagates the undo of it.
		//
		// removedSpans is not that list: it is one entry per split node this
		// edit's RGATreeSplit.deleteNodes call transitions from live to
		// tombstoned (only a node with no removedAt yet enters it), not one
		// per contiguous span. A node already tombstoned before this call
		// never enters it, even when the deletion is recorded in its ledger,
		// so the two still agree on len() == 0: both are empty exactly when
		// this edit inserts nothing and tombstones no previously-live node.
		observable := len(e.content) > 0 || len(removedSpans) > 0

		// A remote change is replayed, never undone: every caller that runs
		// this remotely discards the reverse operation
		// (Document.applyChanges, InternalDocument.ApplyChanges). Building
		// one anyway costs a NormalizePos and a copy of the removed values
		// per change, paid over a replay of the whole change history, which
		// is exactly what the server does on every snapshot, compaction and
		// cache-missing push-pull. Skip it.
		//
		// This is a Go-only shortcut with no wire or behavioral effect: the
		// value is provably discarded. JS has no equivalent because its
		// clients never replay a whole document's history.
		if !source.NeedsReverse() {
			return ExecutionResult{Observable: observable}, nil
		}

		// The anchor is normalized after the edit, against the chain the
		// reverse will actually run on.
		fromPos, err := obj.NormalizePos(e.from)
		if err != nil {
			return ExecutionResult{}, err
		}

		return ExecutionResult{
			Reverse:    e.toReverseOperation(removedValues, fromPos, removedSpans),
			Observable: observable,
		}, nil

	default:
		return ExecutionResult{}, ErrNotApplicableDataType
	}
}

// executeRestore runs the identity-preserving path of a reverse edit: it
// re-removes and revives spans by their original node identities.
func (e *Edit) executeRestore(
	root *crdt.Root,
	obj *crdt.Text,
	source OpSource,
	versionVector time.VersionVector,
) (ExecutionResult, error) {
	// executedAt decides which removal an undo cancels (its actor) and
	// how long GC must hold the tombstone and the ledger entry (its
	// lamport), so it is held to the same causality bound as the span
	// identities above: a change cannot act under a clock it has not
	// seen.
	if err := validateRestoreTickets(
		[]*time.Ticket{e.executedAt}, versionVector); err != nil {
		return ExecutionResult{}, err
	}

	// Identity-preserving reverse op. restoreMode selects the
	// direction: an undo (RestoreModeRestore) revives restoreSpans and
	// re-removes retombstoneSpans; the redo (RestoreModeRetombstone)
	// does the opposite. Both sets are revived/removed by their
	// original identity, never re-inserted as fresh nodes, so relative
	// order is preserved across chained undo/redo. Must mirror the JS
	// EditOperation.execute path so server snapshots match clients.
	toRestore, toRetombstone := e.restoreSpans, e.retombstoneSpans
	if e.restoreMode == crdt.RestoreModeRetombstone {
		toRestore, toRetombstone = e.retombstoneSpans, e.restoreSpans
	}

	// A remote replica reads from/to as the issuer sent them. A replay on
	// the issuer reads the positions it was stacked with instead: from/to
	// may hold the anchors an earlier run of this same op wrote.
	from, to := e.from, e.to
	if source.NeedsReverse() {
		from, to = e.stackedPos()
	}

	// The issuing replica cuts what it revives where its own pieces are
	// not contiguous, before the operation goes out. A replica that
	// purged a piece recreates it from the span alone, and a span that
	// covers pieces something now sits between would come back as one
	// run on the wrong side of that node.
	if source.NeedsReverse() && len(toRestore) > 0 {
		toRestore = obj.SplitRestoreSpans(toRestore)
		if e.restoreMode == crdt.RestoreModeRetombstone {
			e.retombstoneSpans = toRestore
		} else {
			e.restoreSpans = toRestore
		}
	}

	// The reverse restores whatever this op is about to re-remove, and
	// a replica that purges the tombstone before that restore arrives
	// recreates the node from the span alone (Text.Restore). The
	// span's attributes therefore have to describe the run as it
	// stands now, not as it stood when the span was first built: a
	// Style that landed on the run in between lives on the node, not
	// on the span, so without this the purging replica revives bare
	// text while one still holding the tombstone un-tombstones the
	// styled node (#2273). Read before the mutation below, and only
	// when the reverse is kept -- a replayed remote change discards it
	// (see OpSource.NeedsReverse).
	reverseRestore, reverseRetombstone := e.restoreSpans, e.retombstoneSpans
	// The pieces re-removed below name the reverse's spans, and they
	// take their attributes from the spans retombstone is given.
	retombstoneSpans := toRetombstone
	if source.NeedsReverse() && len(toRetombstone) > 0 {
		retombstoneSpans = refreshSpanAttributes(obj, toRetombstone)
		if e.restoreMode == crdt.RestoreModeRetombstone {
			reverseRestore = retombstoneSpans
		} else {
			reverseRetombstone = retombstoneSpans
		}
	}

	// The reverse of an identity-preserving edit keeps both span sets
	// and only flips the direction, so undoing a restore re-removes
	// exactly the characters it revived, still under their original
	// identities. Copying their content into a fresh insertion here
	// would defeat the whole point of the restore path. Built before
	// the mutation, from state the mutation does not touch.
	reverseOp := &Edit{
		parentCreatedAt:  e.parentCreatedAt,
		from:             from,
		to:               to,
		isUndoOp:         true,
		restoreSpans:     reverseRestore,
		restoreMode:      flipRestoreMode(e.restoreMode),
		retombstoneSpans: reverseRetombstone,
	}

	// Whether anything was actually re-removed or revived below. JS
	// builds this path's OpInfos from the change lists retombstone and
	// restore return (edit_operation.ts:175,199): retombstone reports a
	// change per live piece it tombstones, and restore one per node it
	// un-tombstones or recreates. Both are empty when the spans name
	// content that is already in the state they ask for -- the paths
	// are idempotent -- and JS then treats the execution as producing
	// nothing.
	observable := false

	// 1. Re-remove the content the reversed edit inserted (by identity).
	if len(toRetombstone) > 0 {
		tombstoned, err := e.reRemove(root, obj, retombstoneSpans, versionVector, reverseOp)
		if err != nil {
			return ExecutionResult{}, err
		}
		observable = observable || tombstoned
	}

	// 2. Revive the content the reversed edit removed (by identity).
	if len(toRestore) > 0 {
		untombstoned, recreated, stillTombstoned, err := obj.RestoreInView(
			toRestore, e.executedAt, from, to, versionVector)
		if err != nil {
			return ExecutionResult{}, err
		}
		if obj.HasCancelledRemovals() {
			root.RegisterLedgerHolder(obj)
		}
		observable = observable || len(untombstoned) > 0 || len(recreated) > 0

		// Register the still-tombstoned split remainders (which include
		// any split-born target) BEFORE un-registering the
		// un-tombstoned targets, so each target's GCOnlySize is booked
		// before its full size is moved GC->Live. Reversing the order
		// would leak GC size.
		for _, pair := range stillTombstoned {
			root.RegisterGCPair(pair)
		}

		var diff resource.DataSize
		for _, node := range untombstoned {
			root.UnregisterGCPair(crdt.GCPair{Parent: obj.RGATreeSplit(), Child: node})
			diff.Add(node.DataSize())
		}
		for _, node := range recreated {
			diff.Add(node.DataSize())
		}
		root.Acc(diff)

		// The issuer anchors the operation that goes out on the
		// nearest node before the first revived piece that it now sees
		// live. Read after both halves ran, so a node this operation
		// re-removed is not chosen: a peer may purge it before a later
		// replay of the same entry arrives. This anchor is for the wire
		// only: reverseOp above already holds the stacked positions.
		if source.NeedsReverse() {
			if anchor := obj.RestoreAnchorPos(toRestore); anchor != nil {
				e.from, e.to = anchor, anchor
			}
		}
	}

	return ExecutionResult{
		Reverse:    e.identityReverse(reverseOp),
		Observable: observable,
	}, nil
}

// stackedPos returns the head-normalized positions this op was stacked with,
// copying them on its first run. The issuer's anchors are node-relative, and
// a stacked entry is reconciled against remote edits as offsets from the head
// (ReconcileOperation), so a reverse must never inherit them. A position that
// is not head-relative is not one the history wrote; it falls back to the
// head, which the restore resolves like any other head offset.
func (e *Edit) stackedPos() (from, to *crdt.RGATreeSplitNodePos) {
	if e.historyFrom == nil {
		e.historyFrom, e.historyTo = e.from, e.to
		if !isHeadRelative(e.from) || !isHeadRelative(e.to) {
			e.historyFrom, e.historyTo = headPos(), headPos()
		}
	}
	return e.historyFrom, e.historyTo
}

// isHeadRelative tells whether pos is an offset from the text's head, the
// form NormalizePos produces and ReconcileOperation adjusts.
func isHeadRelative(pos *crdt.RGATreeSplitNodePos) bool {
	if pos == nil || pos.ID() == nil {
		return false
	}
	head := crdt.InitialTextNode().ID()
	return pos.ID().CreatedAt().Compare(head.CreatedAt()) == 0 && pos.ID().Offset() == head.Offset()
}

// prepareUndo readies an undo edit's positions for the positional path. It
// reports done, with the result to return, when nothing is left to run.
func (e *Edit) prepareUndo(obj *crdt.Text, source OpSource) (ExecutionResult, bool, error) {
	// An undo edit that inserts nothing changes nothing wherever it sits, but
	// its position can name an offset the text no longer has: stacked entries
	// are reconciled against remote positional edits, not against remote
	// undos and redos, which change the text by identity. Run it as the no-op
	// it is, moved to the head so the copy that goes out to other replicas
	// resolves on every one of them.
	if len(e.content) == 0 {
		e.from, e.to = headPos(), headPos()
		if !source.NeedsReverse() {
			return ExecutionResult{}, true, nil
		}
		return ExecutionResult{Reverse: e.emptyReverse()}, true, nil
	}

	// A reverse's positions were recorded against the chain as it stood when
	// the reverse was built; splits since then have moved them.
	from, err := obj.RefinePos(e.from)
	if err != nil {
		return ExecutionResult{}, true, err
	}
	to, err := obj.RefinePos(e.to)
	if err != nil {
		return ExecutionResult{}, true, err
	}
	e.from, e.to = from, to
	return ExecutionResult{}, false, nil
}

// toReverseOperation builds the operation that undoes this edit from what the
// edit removed (removedValues, removedSpans) and what it inserted (content),
// anchored at the normalized fromPos.
func (e *Edit) toReverseOperation(
	removedValues []string,
	fromPos *crdt.RGATreeSplitNodePos,
	removedSpans []crdt.RestoreSpan,
) Operation {
	if len(removedSpans) > 0 || len(e.content) > 0 {
		// Reverse any edit by identity: revive what it removed
		// (restoreSpans) and re-remove what it inserted (retombstoneSpans),
		// rather than copy-reinserting or position-deleting. A fresh
		// copy-reinserted node sorts ahead of an as-yet-unrevived neighbour
		// and corrupts order across chained undo/redo; a position-based
		// delete of the inserted range reconciles onto the wrong node under a
		// concurrent remote edit. Identity addressing avoids both.
		var restoreSpans []*crdt.RestoreSpan
		if len(removedSpans) > 0 {
			restoreSpans = make([]*crdt.RestoreSpan, 0, len(removedSpans))
			for i := range removedSpans {
				restoreSpans = append(restoreSpans, &removedSpans[i])
			}
		}

		var insertedSpans []*crdt.RestoreSpan
		if len(e.content) > 0 {
			// The insertion is one run born under this edit's own ticket, so
			// it is addressed as [0, len) of that identity.
			//
			// The attributes travel with it. Re-removing a run never reads
			// them, but this same span is what the redo restores once the
			// direction flips, and a replica that collected the tombstone in
			// between has to recreate the node from the span alone. Without
			// them that replica revives bare text while one still holding the
			// tombstone un-tombstones the styled node, and the two diverge
			// (#2273). Left nil when the edit carried none, matching how
			// Text.Edit fills removedSpans for a plain-text node.
			var attrs map[string]string
			if len(e.attributes) > 0 {
				attrs = e.attributes
			}
			insertedSpans = []*crdt.RestoreSpan{{
				CreatedAt:  e.executedAt,
				Start:      0,
				End:        len(utf16.Encode([]rune(e.content))),
				Content:    e.content,
				Attributes: attrs,
			}}
		}

		return &Edit{
			parentCreatedAt:  e.parentCreatedAt,
			from:             fromPos,
			to:               fromPos,
			isUndoOp:         true,
			restoreSpans:     restoreSpans,
			restoreMode:      crdt.RestoreModeRestore,
			retombstoneSpans: insertedSpans,
		}
	}

	// Neither removed nor inserted anything: the reverse is an ordinary
	// no-op edit. Kept rather than dropped so an edit is always undoable,
	// matching the JS SDK.
	//
	// Everything below evaluates to empty in practice. Reaching here requires
	// len(removedSpans) == 0, and Text.Edit fills removedValues and
	// removedSpans in one loop, so removedValues is empty too. The shape is
	// kept as JS has it (edit_operation.ts:300-323) rather than collapsed to
	// a constant, so a future divergence in what Text.Edit reports shows up
	// as a behavior difference rather than as silently unreachable code that
	// someone already deleted.

	// JS keys this on removedValues.length === 1 and reads the attributes off
	// the removed value itself. Go's removedValues carries only text, so the
	// attributes come from the parallel removedSpans entry -- the length
	// check on it is a bounds guard for that indexing, not a second
	// condition JS is missing.
	var attributes map[string]string
	if len(removedValues) == 1 && len(removedSpans) > 0 {
		attributes = removedSpans[0].Attributes
	}

	return &Edit{
		parentCreatedAt: e.parentCreatedAt,
		from:            fromPos,
		to: crdt.NewRGATreeSplitNodePos(
			fromPos.ID(),
			fromPos.RelativeOffset()+len(utf16.Encode([]rune(e.content))),
		),
		// NOTE: joining a slice that is always empty here, and the only use
		// of the strings import. It mirrors JS's removedValues.map(...).join('')
		// and is deliberate -- do not drop it as dead code without also
		// revisiting the block comment above.
		content:     strings.Join(removedValues, ""),
		attributes:  attributes,
		isUndoOp:    true,
		restoreMode: crdt.RestoreModeNone,
	}
}

// refreshSpanAttributes returns spans addressing the same characters as the
// given ones, but carrying the attributes that content holds right now, read
// off the split chain.
//
// A span's attributes are a snapshot: the span built for an insert carries
// what the insert applied (toReverseOperation), and the one built for a
// removal carries what the removed node held (Text.Edit). Either goes stale
// while the span waits on the undo stack, since a Style lands on the node and
// not on the span.
//
// Each span is split at the boundaries of the pieces covering it, so a style
// over part of a run is reported on that part alone; neighbouring pieces that
// agree are merged back, leaving the common unstyled run a single span. A
// region no piece covers was purged here, so it keeps the span's own
// attributes -- there is nothing live left to read.
func refreshSpanAttributes(text *crdt.Text, spans []*crdt.RestoreSpan) []*crdt.RestoreSpan {
	pieces := piecesByInsertion(text, spans)

	refreshed := make([]*crdt.RestoreSpan, 0, len(spans))
	for _, span := range spans {
		content := utf16.Encode([]rune(span.Content))
		if span.End-span.Start != len(content) {
			// The content does not measure the range it claims, so it cannot
			// be sliced per piece. Leave the span exactly as it came.
			refreshed = append(refreshed, span)
			continue
		}

		var parts []*crdt.RestoreSpan
		add := func(start, end int, attrs map[string]string) {
			if start >= end {
				return
			}
			if n := len(parts); n > 0 && maps.Equal(parts[n-1].Attributes, attrs) {
				parts[n-1].End = end
				parts[n-1].Content = string(utf16.Decode(
					content[parts[n-1].Start-span.Start : end-span.Start]))
				return
			}
			parts = append(parts, &crdt.RestoreSpan{
				CreatedAt:  span.CreatedAt,
				Start:      start,
				End:        end,
				Content:    string(utf16.Decode(content[start-span.Start : end-span.Start])),
				Attributes: attrs,
			})
		}

		cursor := span.Start
		for _, piece := range pieces[span.CreatedAt.Key()] {
			start := piece.ID().Offset()
			end := start + piece.Value().Len()
			if end <= cursor {
				continue
			}
			if start >= span.End {
				break
			}
			add(cursor, min(start, span.End), span.Attributes)
			cursor = max(cursor, start)
			add(cursor, min(end, span.End), attributesOf(piece))
			cursor = min(end, span.End)
		}
		add(cursor, span.End, span.Attributes)

		refreshed = append(refreshed, parts...)
	}

	return refreshed
}

// piecesByInsertion indexes the chain's nodes by the insertion they belong to,
// ascending by offset, keeping only the insertions the given spans name. The
// walk is over the whole chain, which is why the caller only runs it for a
// reverse it actually keeps.
func piecesByInsertion(
	text *crdt.Text,
	spans []*crdt.RestoreSpan,
) map[string][]*crdt.RGATreeSplitNode[*crdt.TextValue] {
	wanted := make(map[string]struct{}, len(spans))
	for _, span := range spans {
		wanted[span.CreatedAt.Key()] = struct{}{}
	}

	pieces := make(map[string][]*crdt.RGATreeSplitNode[*crdt.TextValue], len(wanted))
	for _, node := range text.Nodes() {
		key := node.ID().CreatedAt().Key()
		if _, ok := wanted[key]; !ok {
			continue
		}
		pieces[key] = append(pieces[key], node)
	}

	// Pieces of one insertion sit in offset order in the chain today, but
	// nothing in the restore path guarantees it, and reading them out of order
	// would mis-attribute a style to its neighbour.
	for _, nodes := range pieces {
		slices.SortFunc(nodes, func(a, b *crdt.RGATreeSplitNode[*crdt.TextValue]) int {
			return cmp.Compare(a.ID().Offset(), b.ID().Offset())
		})
	}

	return pieces
}

// attributesOf returns the style attributes the given piece carries, nil when
// it carries none -- the convention Text.Edit uses when it fills removedSpans,
// and what Text.Restore treats as "no attributes".
func attributesOf(piece *crdt.RGATreeSplitNode[*crdt.TextValue]) map[string]string {
	attrs := piece.Value().Attrs()
	if attrs.Len() == 0 {
		return nil
	}
	return attrs.Elements()
}

// identityReverse returns reverse, or -- when both of its span sets came out
// empty -- an ordinary no-op edit anchored at the text's head.
//
// A reverse with no spans has nothing to revive and nothing to re-remove, but
// it still has to exist: dropping it would leave the undo stack one entry
// short of the redo stack, so a later redo would replay the wrong entry. It
// cannot be kept in identity form either -- a restore mode without spans is
// rejected on the wire (converter.ErrInvalidRestoreSpan) -- so it degrades to
// the same shape an edit that removed and inserted nothing reverses to: an
// empty edit over an empty range, which runs as a no-op and reverses to
// another one.
func (e *Edit) identityReverse(reverse *Edit) Operation {
	if len(reverse.restoreSpans) > 0 || len(reverse.retombstoneSpans) > 0 {
		return reverse
	}
	return e.emptyReverse()
}

// emptyReverse returns an empty undo edit at the head of this op's text: the
// reverse of an edit that changes nothing.
func (e *Edit) emptyReverse() *Edit {
	return &Edit{
		parentCreatedAt: e.parentCreatedAt,
		from:            headPos(),
		to:              headPos(),
		isUndoOp:        true,
		restoreMode:     crdt.RestoreModeNone,
	}
}

// headPos returns the position at the start of the head node, the one node
// of a text GC never purges.
func headPos() *crdt.RGATreeSplitNodePos {
	return crdt.NewRGATreeSplitNodePos(crdt.InitialTextNode().ID(), 0)
}

// reRemove re-removes the characters in spans by identity and points the
// reverse at the pieces the removal was recorded on: naming it on a piece
// someone else removed would cancel a removal that piece never had, and a
// replica that purged the piece could not tell. It reports whether anything
// was tombstoned.
func (e *Edit) reRemove(
	root *crdt.Root,
	text *crdt.Text,
	spans []*crdt.RestoreSpan,
	versionVector time.VersionVector,
	reverse *Edit,
) (bool, error) {
	pairs, tombstoned, diff, recorded, err := text.Retombstone(spans, e.executedAt, versionVector)
	if err != nil {
		return false, err
	}
	if e.restoreMode == crdt.RestoreModeRetombstone {
		reverse.restoreSpans = recorded
	} else {
		reverse.retombstoneSpans = recorded
	}
	for _, pair := range pairs {
		root.RegisterGCPair(pair)
	}
	root.Acc(diff)
	return tombstoned, nil
}

// flipRestoreMode returns the direction that undoes the given one: undoing a
// restore re-removes, and undoing a re-removal restores.
func flipRestoreMode(mode crdt.RestoreMode) crdt.RestoreMode {
	if mode == crdt.RestoreModeRetombstone {
		return crdt.RestoreModeRestore
	}
	return crdt.RestoreModeRetombstone
}

// validateRestoreIdentities rejects restore/retombstone spans whose node
// identity the acting change could not causally have observed. A legitimate
// restore only revives content the client previously saw (and therefore
// deleted), so each span's createdAt lamport must not exceed the actor's
// clock as known to the change's version vector, and the actor must be
// present in it. An empty version vector marks the trusted local path
// (json package application), where no such check applies.
func validateRestoreIdentities(
	spans []*crdt.RestoreSpan,
	versionVector time.VersionVector,
) error {
	if len(spans) == 0 {
		return nil
	}
	createdAts := make([]*time.Ticket, 0, len(spans))
	for _, span := range spans {
		createdAts = append(createdAts, span.CreatedAt)
	}
	return validateRestoreTickets(createdAts, versionVector)
}

// validateRestoreTickets rejects any restore identity the acting change could
// not causally have observed (actor absent from the version vector, or a
// lamport beyond the actor's known clock). An empty version vector marks the
// trusted local path (json application). Shared by the Text and Tree restore
// paths.
func validateRestoreTickets(
	createdAts []*time.Ticket,
	versionVector time.VersionVector,
) error {
	if len(createdAts) == 0 || len(versionVector) == 0 {
		return nil
	}

	for _, createdAt := range createdAts {
		known, ok := versionVector.Get(createdAt.ActorID())
		if !ok || createdAt.Lamport() > known {
			return ErrUnknownRestoreIdentity
		}
	}
	return nil
}

// From returns the start point of the editing range.
func (e *Edit) From() *crdt.RGATreeSplitNodePos {
	return e.from
}

// To returns the end point of the editing range.
func (e *Edit) To() *crdt.RGATreeSplitNodePos {
	return e.to
}

// ExecutedAt returns execution time of this operation.
func (e *Edit) ExecutedAt() *time.Ticket {
	return e.executedAt
}

// SetActor sets the given actor to this operation.
func (e *Edit) SetActor(actorID time.ActorID) {
	e.executedAt = e.executedAt.SetActorID(actorID)
}

// SetExecutedAt sets the given execution time to this operation.
func (e *Edit) SetExecutedAt(executedAt *time.Ticket) {
	e.executedAt = executedAt
}

// ParentCreatedAt returns the creation time of the Text.
func (e *Edit) ParentCreatedAt() *time.Ticket {
	return e.parentCreatedAt
}

// Content returns the content of Edit.
func (e *Edit) Content() string {
	return e.content
}

// Attributes returns the attributes of this Edit.
func (e *Edit) Attributes() map[string]string {
	return e.attributes
}

// RestoreSpans returns the identity-preserving restore payload.
func (e *Edit) RestoreSpans() []*crdt.RestoreSpan {
	return e.restoreSpans
}

// RestoreMode returns the identity-preserving mode of this Edit.
func (e *Edit) RestoreMode() crdt.RestoreMode {
	return e.restoreMode
}

// RetombstoneSpans returns the companion span set (content the reversed edit
// inserted) for an identity-preserving reverse op.
func (e *Edit) RetombstoneSpans() []*crdt.RestoreSpan {
	return e.retombstoneSpans
}

// ContentLen returns the length of Content in UTF-16 code units, the unit
// RGATreeSplit positions are measured in.
func (e *Edit) ContentLen() int {
	return len(utf16.Encode([]rune(e.content)))
}

// NormalizePos converts this Edit's from/to positions into absolute offsets
// from the head of the parent Text's physical split chain. It mirrors
// EditOperation.normalizePos in the JS SDK (edit_operation.ts:327-347),
// which throws on the failure paths below; Go reports them via the third
// return value instead.
//
// It is only ever called on an operation that has already executed against
// root (see the applyChanges reconciliation loop in document.go), so the
// parent Text is guaranteed to resolve and failure here would indicate an
// invariant violation elsewhere in the caller. But (0, 0) is also a
// legitimate normalized position, so degrading to it silently on failure
// would be indistinguishable from that legitimate case -- a caller that
// skipped the check could reconcile every stacked entry in the document by
// a bogus amount. The bool return makes "did not normalize" impossible to
// mistake for "normalized to offset 0".
//
// An identity-preserving edit reports no range either, like JS, which returns
// an empty one. It edits no positional range: its positions only anchor a
// piece that has to be recreated, and they may name a node this replica
// purged. The floor lookup would then land on another piece of that node's
// insertion and report from < to, shifting every stacked entry behind it.
func (e *Edit) NormalizePos(root *crdt.Root) (int, int, bool) {
	if e.restoreMode != crdt.RestoreModeNone {
		return 0, 0, false
	}

	parent := root.FindByCreatedAt(e.parentCreatedAt)
	text, ok := parent.(*crdt.Text)
	if !ok {
		return 0, 0, false
	}

	fromPos, err := text.NormalizePos(e.from)
	if err != nil {
		return 0, 0, false
	}
	toPos, err := text.NormalizePos(e.to)
	if err != nil {
		return 0, 0, false
	}

	return fromPos.RelativeOffset(), toPos.RelativeOffset(), true
}

// ReconcileOperation adjusts this Edit's from/to positions in place so a
// pending undo/redo entry stays correct after a remote edit executes on the
// same Text. It mirrors EditOperation.reconcileOperation in the JS SDK
// (edit_operation.ts:349-410). remoteFrom, remoteTo, and contentLen describe
// the remote edit in the same normalized offset domain as NormalizePos.
//
// NOTE: restoreSpans/retombstoneSpans address content by identity
// (createdAt + offset), so from/to are never used to locate the restored
// range itself. But from is also the fallback anchor for when every related
// piece has been GC'd, so it still needs to track concurrent remote edits
// like any other undo position -- only the identity payload
// (restoreSpans/retombstoneSpans) must stay untouched, and this method never
// reads or writes either.
func (e *Edit) ReconcileOperation(remoteFrom, remoteTo, contentLen int) {
	if !e.isUndoOp {
		return
	}
	if remoteFrom > remoteTo {
		return
	}

	remoteRangeLen := remoteTo - remoteFrom
	localFrom := e.from.RelativeOffset()
	localTo := e.to.RelativeOffset()

	apply := func(na, nb int) {
		e.from = crdt.NewRGATreeSplitNodePos(e.from.ID(), max(0, na))
		e.to = crdt.NewRGATreeSplitNodePos(e.to.ID(), max(0, nb))
	}

	// Case 1: remote edit is to the left of the undo range.
	// [--remote--]  [--undo--]
	if remoteTo <= localFrom {
		apply(localFrom-remoteRangeLen+contentLen, localTo-remoteRangeLen+contentLen)
		return
	}

	// Case 2: remote edit is to the right of the undo range.
	// [--undo--]  [--remote--]
	if localTo <= remoteFrom {
		return
	}

	// Case 3: undo range is contained within the remote range.
	// [-------remote-------]
	//      [--undo--]
	if remoteFrom <= localFrom && localTo <= remoteTo && remoteFrom != remoteTo {
		apply(remoteFrom, remoteFrom)
		return
	}

	// Case 4: remote range is contained within the undo range.
	//      [--remote--]
	// [---------undo---------]
	if localFrom <= remoteFrom && remoteTo <= localTo && localFrom != localTo {
		apply(localFrom, localTo-remoteRangeLen+contentLen)
		return
	}

	// Case 5: remote range overlaps the start of the undo range.
	// [---remote---]
	//      [---undo---]
	if remoteFrom < localFrom && localFrom < remoteTo && remoteTo < localTo {
		apply(remoteFrom, remoteFrom+(localTo-remoteTo))
		return
	}

	// Case 6: remote range overlaps the end of the undo range.
	//      [---remote---]
	// [---undo---]
	if localFrom < remoteFrom && remoteFrom < localTo && localTo < remoteTo {
		apply(localFrom, remoteFrom)
	}
}
