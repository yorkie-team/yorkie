/*
 * Copyright 2026 The Yorkie Authors. All rights reserved.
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
	"errors"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// FlatTreeEdit deletes the tokens in [from, to) of a FlatTree and inserts
// content at from, or, as an undo or redo, revives and re-removes token runs
// by identity (restore and retombstone spans).
type FlatTreeEdit struct {
	parentCreatedAt  *time.Ticket
	from             *crdt.RGATreeSplitNodePos
	to               *crdt.RGATreeSplitNodePos
	content          *crdt.FlatTokens
	executedAt       *time.Ticket
	restoreSpans     []*crdt.FlatRestoreSpan
	restoreMode      crdt.RestoreMode
	retombstoneSpans []*crdt.FlatRestoreSpan

	// lasting marks a local edit an undo does not take back: the markers
	// that make a virtual node real (see SetLasting). It is not encoded;
	// only the local execution reads it.
	lasting bool
}

// SetLasting makes an undo leave the edit in place. An edit that makes a
// virtual node real is not undone with the change it serves: the view
// shows the node the same either way, and the markers written inside it
// store their levels less its deepening, which a removal would take away.
// Its reverse writes nothing (an empty style on its first marker that keeps
// reversing to itself), so a change made of it alone still takes one undo
// step and one redo step, as when the reverse removed it.
func (e *FlatTreeEdit) SetLasting() {
	e.lasting = true
}

// NewFlatTreeEdit creates a new instance of FlatTreeEdit.
func NewFlatTreeEdit(
	parentCreatedAt *time.Ticket,
	from, to *crdt.RGATreeSplitNodePos,
	content *crdt.FlatTokens,
	executedAt *time.Ticket,
	restoreSpans []*crdt.FlatRestoreSpan,
	restoreMode crdt.RestoreMode,
	retombstoneSpans []*crdt.FlatRestoreSpan,
) *FlatTreeEdit {
	return &FlatTreeEdit{
		parentCreatedAt:  parentCreatedAt,
		from:             from,
		to:               to,
		content:          content,
		executedAt:       executedAt,
		restoreSpans:     restoreSpans,
		restoreMode:      restoreMode,
		retombstoneSpans: retombstoneSpans,
	}
}

// ValidateRestore checks the identity-preserving half of this edit against
// the version vector of the change that carries it: every span identity,
// and the edit's own ticket, must be causally known to that change, and
// every span must address tokens an insertion can hold. An edit with no
// restore mode passes.
func (e *FlatTreeEdit) ValidateRestore(versionVector time.VersionVector) error {
	if e.restoreMode == crdt.RestoreModeNone && len(e.restoreSpans) == 0 && len(e.retombstoneSpans) == 0 {
		return nil
	}
	if err := validateFlatRestoreIdentities(e.restoreSpans, versionVector); err != nil {
		return err
	}
	if err := validateFlatRestoreIdentities(e.retombstoneSpans, versionVector); err != nil {
		return err
	}
	return validateRestoreTickets([]*time.Ticket{e.executedAt}, versionVector)
}

func validateFlatRestoreIdentities(spans []*crdt.FlatRestoreSpan, versionVector time.VersionVector) error {
	createdAts := make([]*time.Ticket, 0, len(spans))
	for _, span := range spans {
		if span.Start < 0 || span.End < span.Start {
			return ErrInvalidRestoreSpanOffset
		}
		createdAts = append(createdAts, span.CreatedAt)
	}
	return validateRestoreTickets(createdAts, versionVector)
}

// Execute executes this operation on the given FlatTree.
func (e *FlatTreeEdit) Execute(root *crdt.Root, source OpSource, vv time.VersionVector) (ExecutionResult, error) {
	tree, ok := root.FindByCreatedAt(e.parentCreatedAt).(*crdt.FlatTree)
	if !ok {
		return ExecutionResult{}, ErrNotApplicableDataType
	}

	if e.restoreMode != crdt.RestoreModeNone || len(e.restoreSpans) > 0 || len(e.retombstoneSpans) > 0 {
		if err := e.ValidateRestore(vv); err != nil {
			return ExecutionResult{}, err
		}
		return e.executeRestore(root, tree, source, vv)
	}

	var content *crdt.FlatTokens
	if e.content != nil {
		content = e.content.DeepCopy().(*crdt.FlatTokens)
	}
	pairs, diff, removedSpans, err := tree.Edit(e.from, e.to, content, e.executedAt, vv)
	root.Acc(diff)
	for _, pair := range pairs {
		root.RegisterGCPair(pair)
	}
	if err != nil {
		return ExecutionResult{}, err
	}
	observable := (e.content != nil && e.content.Len() > 0) || len(removedSpans) > 0
	if !source.NeedsReverse() {
		return ExecutionResult{Observable: observable}, nil
	}
	if e.lasting {
		reverse := NewFlatTreeStyle(e.parentCreatedAt, crdt.NewRGATreeSplitNodeID(e.executedAt, 0), nil, nil, nil)
		reverse.placeholder = true
		return ExecutionResult{Reverse: reverse, Observable: observable}, nil
	}

	var inserted []*crdt.FlatRestoreSpan
	if e.content != nil && e.content.Len() > 0 {
		inserted = []*crdt.FlatRestoreSpan{{
			CreatedAt: e.executedAt,
			Start:     0,
			End:       e.content.Len(),
			Value:     e.content.DeepCopy().(*crdt.FlatTokens),
		}}
	}
	if len(removedSpans) == 0 && inserted == nil {
		return ExecutionResult{Observable: observable}, nil
	}
	anchor, err := tree.NormalizePos(e.from)
	if err != nil {
		return ExecutionResult{}, err
	}
	return ExecutionResult{
		Reverse: NewFlatTreeEdit(e.parentCreatedAt, anchor, anchor, nil, nil,
			removedSpans, crdt.RestoreModeRestore, inserted),
		Observable: observable,
	}, nil
}

// executeRestore runs an undo or redo: it re-removes one span set and
// revives the other, by identity.
func (e *FlatTreeEdit) executeRestore(
	root *crdt.Root,
	tree *crdt.FlatTree,
	source OpSource,
	vv time.VersionVector,
) (ExecutionResult, error) {
	isRetombstone := e.restoreMode == crdt.RestoreModeRetombstone
	toRestore, toRetombstone := e.restoreSpans, e.retombstoneSpans
	if isRetombstone {
		toRestore, toRetombstone = e.retombstoneSpans, e.restoreSpans
	}

	// Checked before the re-removal. A span no honest undo sends (tokens
	// of other kinds than those it names, or a range no piece covers) is
	// refused alike on every replica, whatever its GC has done (see
	// RGATreeSplit.validateRestore). A replayed edit is then a no-op rather
	// than an error: the push path cannot check it without the document, so
	// a change carrying one may be stored, and its replay must not stop a
	// rebuild of the document. A local undo or redo reports it.
	if len(toRestore) > 0 {
		if err := tree.ValidateRestore(toRestore); err != nil {
			if errors.Is(err, crdt.ErrInvalidRestoreValue) && !source.NeedsReverse() {
				return ExecutionResult{}, nil
			}
			return ExecutionResult{}, err
		}
	}

	// The reverse names only the pieces the removal was recorded on, as
	// Edit does: naming it on a piece someone else removed would cancel a
	// removal that piece never had.
	observable := false
	var recorded []*crdt.FlatRestoreSpan
	if len(toRetombstone) > 0 {
		pairs, tombstoned, diff, spans, err := tree.Retombstone(toRetombstone, e.executedAt, vv)
		if err != nil {
			return ExecutionResult{}, err
		}
		recorded = spans
		observable = tombstoned
		root.Acc(diff)
		for _, pair := range pairs {
			root.RegisterGCPair(pair)
		}
	}
	if len(toRestore) > 0 {
		// On an error after the spans were checked, what was restored is
		// still accounted before the error is returned.
		untombstoned, recreated, stillTombstoned, ghostDiff, err := tree.RestoreValidated(toRestore, e.executedAt, e.from)
		if tree.HasCancelledRemovals() {
			root.RegisterLedgerHolder(tree)
		}
		observable = observable || len(untombstoned) > 0 || len(recreated) > 0
		for _, pair := range stillTombstoned {
			root.RegisterGCPair(pair)
		}
		diff := ghostDiff
		for _, node := range untombstoned {
			root.UnregisterGCPair(crdt.GCPair{Parent: tree.RGATreeSplit(), Child: node})
			diff.Add(node.DataSize())
		}
		for _, node := range recreated {
			diff.Add(node.DataSize())
		}
		root.Acc(diff)
		if err != nil {
			return ExecutionResult{}, err
		}
	}

	if !source.NeedsReverse() {
		return ExecutionResult{Observable: observable}, nil
	}
	// The reverse keeps the span sets and flips the direction; the
	// re-removed set is the pieces the removal was recorded on.
	restoreSpans, retombstoneSpans := e.restoreSpans, e.retombstoneSpans
	mode := crdt.RestoreModeRetombstone
	if isRetombstone {
		mode = crdt.RestoreModeRestore
	}
	if len(toRetombstone) > 0 {
		if isRetombstone {
			restoreSpans = recorded
		} else {
			retombstoneSpans = recorded
		}
	}
	return ExecutionResult{
		Reverse: NewFlatTreeEdit(e.parentCreatedAt, e.from, e.to, nil, nil,
			restoreSpans, mode, retombstoneSpans),
		Observable: observable,
	}, nil
}

// ExecutedAt returns execution time of this operation.
func (e *FlatTreeEdit) ExecutedAt() *time.Ticket { return e.executedAt }

// SetActor sets the given actor to this operation.
func (e *FlatTreeEdit) SetActor(actorID time.ActorID) {
	e.executedAt = e.executedAt.SetActorID(actorID)
}

// SetExecutedAt sets the given execution time to this operation.
func (e *FlatTreeEdit) SetExecutedAt(executedAt *time.Ticket) { e.executedAt = executedAt }

// ParentCreatedAt returns the creation time of the FlatTree.
func (e *FlatTreeEdit) ParentCreatedAt() *time.Ticket { return e.parentCreatedAt }

// From returns the start of the range.
func (e *FlatTreeEdit) From() *crdt.RGATreeSplitNodePos { return e.from }

// To returns the end of the range.
func (e *FlatTreeEdit) To() *crdt.RGATreeSplitNodePos { return e.to }

// Content returns the inserted tokens (nil: none). Its Scope is the scope of
// the insertion.
func (e *FlatTreeEdit) Content() *crdt.FlatTokens { return e.content }

// RestoreSpans returns the spans an undo revives.
func (e *FlatTreeEdit) RestoreSpans() []*crdt.FlatRestoreSpan { return e.restoreSpans }

// RestoreMode returns the restore direction.
func (e *FlatTreeEdit) RestoreMode() crdt.RestoreMode { return e.restoreMode }

// RetombstoneSpans returns the spans an undo re-removes.
func (e *FlatTreeEdit) RetombstoneSpans() []*crdt.FlatRestoreSpan { return e.retombstoneSpans }

// FlatTreeStyle writes attributes on one marker with last-writer-wins. A
// non-nil last makes it a range write (see crdt.FlatStyleRegion). Its
// reverse writes back the previous values; that of a range write is
// expanded by the undo into one write per marker (see ExpandUndo), as the
// markers of the range may have held different values.
type FlatTreeStyle struct {
	parentCreatedAt *time.Ticket
	markerID        *crdt.RGATreeSplitNodeID
	writes          []crdt.FlatAttrWrite
	last            *crdt.RGATreeSplitNodeID
	executedAt      *time.Ticket

	// placeholder marks the reverse of a lasting edit (see
	// FlatTreeEdit.SetLasting): it writes nothing and reverses to itself.
	// It is not encoded; only the local execution reads it.
	placeholder bool

	// undo, on the reverse of a range write, is what the write changed on
	// each marker (see ExpandUndo). It is not encoded.
	undo *crdt.FlatStyleUndo
}

// NewFlatTreeStyle creates a new instance of FlatTreeStyle.
func NewFlatTreeStyle(
	parentCreatedAt *time.Ticket,
	markerID *crdt.RGATreeSplitNodeID,
	writes []crdt.FlatAttrWrite,
	last *crdt.RGATreeSplitNodeID,
	executedAt *time.Ticket,
) *FlatTreeStyle {
	return &FlatTreeStyle{
		parentCreatedAt: parentCreatedAt,
		markerID:        markerID,
		writes:          writes,
		last:            last,
		executedAt:      executedAt,
	}
}

// Execute executes this operation on the given FlatTree.
func (e *FlatTreeStyle) Execute(root *crdt.Root, source OpSource, _ time.VersionVector) (ExecutionResult, error) {
	tree, ok := root.FindByCreatedAt(e.parentCreatedAt).(*crdt.FlatTree)
	if !ok {
		return ExecutionResult{}, ErrNotApplicableDataType
	}
	prevs, pairs, grew := tree.SetAttrs(e.markerID, e.writes, e.executedAt, e.last)
	for _, pair := range pairs {
		root.RegisterGCPair(pair)
	}
	root.Acc(grew.Live)
	root.AccGC(grew.GC)
	// a range write may change other markers even when its own kept a newer
	// value
	observable := len(prevs) > 0 || e.last != nil
	if e.placeholder && source.NeedsReverse() {
		reverse := NewFlatTreeStyle(e.parentCreatedAt, e.markerID, nil, nil, nil)
		reverse.placeholder = true
		return ExecutionResult{Reverse: reverse}, nil
	}
	if !source.NeedsReverse() || len(prevs) == 0 {
		return ExecutionResult{Observable: observable}, nil
	}
	if e.last == nil {
		return ExecutionResult{
			Reverse:    NewFlatTreeStyle(e.parentCreatedAt, e.markerID, prevs[0].Writes, nil, nil),
			Observable: true,
		}, nil
	}
	var writes []crdt.FlatAttrWrite
	if prevs[0].MarkerID.Equal(e.markerID) {
		writes = prevs[0].Writes
	}
	reverse := NewFlatTreeStyle(e.parentCreatedAt, e.markerID, writes, e.last, nil)
	reverse.undo = &crdt.FlatStyleUndo{Ticket: e.executedAt, Prevs: prevs}
	return ExecutionResult{Reverse: reverse, Observable: true}, nil
}

// HasUndo tells whether this is the reverse of a range write, which the
// undo expands with ExpandUndo before it runs.
func (e *FlatTreeStyle) HasUndo() bool { return e.undo != nil }

// ExpandUndo returns the writes that undo the range write this reverses
// (see crdt.FlatTree.UndoTargets), unissued: each piece of the range gets
// back its own previous value, as a range write up to the next piece so
// that a copy a concurrent split makes of it gets the value too, and a
// piece another write set since keeps its value. A single range write
// cannot say that, so the undo sends these instead of this operation. Each
// is a range write of its own, so its reverse is expanded the same way and
// the redo is too.
func (e *FlatTreeStyle) ExpandUndo(root *crdt.Root) ([]*FlatTreeStyle, error) {
	tree, ok := root.FindByCreatedAt(e.parentCreatedAt).(*crdt.FlatTree)
	if !ok {
		return nil, ErrNotApplicableDataType
	}
	var ops []*FlatTreeStyle
	for _, target := range tree.UndoTargets(e.markerID, e.last, e.undo) {
		ops = append(ops, NewFlatTreeStyle(e.parentCreatedAt, target.MarkerID, target.Writes, target.Last, nil))
	}
	return ops, nil
}

// ExecutedAt returns execution time of this operation.
func (e *FlatTreeStyle) ExecutedAt() *time.Ticket { return e.executedAt }

// SetActor sets the given actor to this operation.
func (e *FlatTreeStyle) SetActor(actorID time.ActorID) {
	e.executedAt = e.executedAt.SetActorID(actorID)
}

// SetExecutedAt sets the given execution time to this operation.
func (e *FlatTreeStyle) SetExecutedAt(executedAt *time.Ticket) { e.executedAt = executedAt }

// ParentCreatedAt returns the creation time of the FlatTree.
func (e *FlatTreeStyle) ParentCreatedAt() *time.Ticket { return e.parentCreatedAt }

// MarkerID returns the id of the marker this operation writes on.
func (e *FlatTreeStyle) MarkerID() *crdt.RGATreeSplitNodeID { return e.markerID }

// Writes returns the attribute writes.
func (e *FlatTreeStyle) Writes() []crdt.FlatAttrWrite { return e.writes }

// Last returns the end of a range write, or nil for a write on the marker
// alone.
func (e *FlatTreeStyle) Last() *crdt.RGATreeSplitNodeID { return e.last }
