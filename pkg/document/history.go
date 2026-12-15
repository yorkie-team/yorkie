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

package document

import (
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// MaxUndoRedoStackDepth is the maximum depth of the undo/redo stacks. It
// mirrors the JS SDK's MaxUndoRedoStackDepth.
const MaxUndoRedoStackDepth = 50

// HistoryOperation is a single entry in an undo/redo stack. Op is nil when
// this entry carries a presence change instead of an operation.
type HistoryOperation struct {
	Op operations.Operation

	// Presence holds the values undo restores, keyed by presence key.
	Presence presence.Data

	// PresenceAbsentKeys names the presence keys the reversed change
	// introduced. They held nothing before it, so undo removes them rather
	// than setting them to the empty string. See change.Context's
	// ReversePresence.
	PresenceAbsentKeys []string
}

// History stores the undo/redo stacks of a document. Each entry is the set of
// reverse operations produced by one change.
type History struct {
	undoStack [][]HistoryOperation
	redoStack [][]HistoryOperation

	// forward holds where each slot a local collection purged stood, for the
	// anchors stacked operations captured before the purge. It only holds
	// records for keys some stacked anchor names; see PruneForward.
	forward crdt.SlotForwarding
}

// NewHistory creates a new instance of History.
func NewHistory() *History {
	return &History{}
}

// HasUndo reports whether there is anything to undo.
func (h *History) HasUndo() bool { return len(h.undoStack) > 0 }

// HasRedo reports whether there is anything to redo.
func (h *History) HasRedo() bool { return len(h.redoStack) > 0 }

// IsEmpty reports whether every stack a Reconcile method walks is empty, in
// which case each of them is a no-op and a caller may skip computing the
// arguments it would pass. It lives beside those methods so a stack added to
// one is added here too.
func (h *History) IsEmpty() bool { return !h.HasUndo() && !h.HasRedo() }

// PushUndo pushes the reverse operations of a change onto the undo stack,
// dropping the oldest entry when the stack is full.
func (h *History) PushUndo(ops []HistoryOperation) {
	if len(h.undoStack) >= MaxUndoRedoStackDepth {
		h.undoStack = h.undoStack[1:]
	}
	h.undoStack = append(h.undoStack, ops)
}

// PopUndo pops the most recent entry off the undo stack. It returns nil when
// the stack is empty.
func (h *History) PopUndo() []HistoryOperation {
	if len(h.undoStack) == 0 {
		return nil
	}
	ops := h.undoStack[len(h.undoStack)-1]
	h.undoStack = h.undoStack[:len(h.undoStack)-1]
	return ops
}

// PushRedo pushes the reverse operations of a change onto the redo stack,
// dropping the oldest entry when the stack is full.
func (h *History) PushRedo(ops []HistoryOperation) {
	if len(h.redoStack) >= MaxUndoRedoStackDepth {
		h.redoStack = h.redoStack[1:]
	}
	h.redoStack = append(h.redoStack, ops)
}

// PopRedo pops the most recent entry off the redo stack. It returns nil when
// the stack is empty.
func (h *History) PopRedo() []HistoryOperation {
	if len(h.redoStack) == 0 {
		return nil
	}
	ops := h.redoStack[len(h.redoStack)-1]
	h.redoStack = h.redoStack[:len(h.redoStack)-1]
	return ops
}

// ClearUndo empties the undo stack and drops the forwarding records only its
// operations named.
func (h *History) ClearUndo() {
	h.undoStack = nil
	h.dropUnnamedForward()
}

// ClearRedo empties the redo stack and drops the forwarding records only its
// operations named.
func (h *History) ClearRedo() {
	h.redoStack = nil
	h.dropUnnamedForward()
}

// RecordPurge records the slot that followed a purged slot (nil at the tail).
// Document installs it as the root's purge observer while the history holds
// anything a purge could strand.
func (h *History) RecordPurge(slot, next *time.Ticket) {
	if h.forward == nil {
		h.forward = make(crdt.SlotForwarding)
	}
	// A record a replay left is more precise: it names the newest slot placed
	// at this anchor, which is where the anchor's place now ends.
	if _, ok := h.forward[slot.Key()]; ok {
		return
	}
	h.forward[slot.Key()] = next
}

// PruneForward drops every forwarding record no stacked anchor names, after
// pointing the ones that stay at the end of their chains. Run after each
// collection, it keeps the records bounded by the anchors the stacks hold,
// not by how many slots were ever purged.
func (h *History) PruneForward() {
	if len(h.forward) == 0 {
		return
	}
	h.forward.Compress(h.namedAnchors())
	if len(h.forward) == 0 {
		h.forward = nil
	}
}

// dropUnnamedForward drops every forwarding record no stacked anchor names,
// leaving the others as they are. It runs whenever the stacks lose
// operations -- after a replay and when a stack is cleared -- so records do
// not pile up between collections, or without any. A record no stacked
// anchor names is never needed again: an anchor pushed later names a slot
// the document holds at that point.
func (h *History) dropUnnamedForward() {
	if len(h.forward) == 0 {
		return
	}
	keep := h.namedAnchors()
	for key := range h.forward {
		if _, ok := keep[key]; !ok {
			delete(h.forward, key)
		}
	}
	if len(h.forward) == 0 {
		h.forward = nil
	}
}

// namedAnchors returns the keys of the anchors the stacked Add and Move
// operations name.
func (h *History) namedAnchors() map[string]struct{} {
	keep := make(map[string]struct{})
	collect := func(stack [][]HistoryOperation) {
		for _, entries := range stack {
			for _, entry := range entries {
				var prev *time.Ticket
				switch op := entry.Op.(type) {
				case *operations.Add:
					prev = op.PrevCreatedAt()
				case *operations.Move:
					prev = op.PrevCreatedAt()
				}
				if prev != nil {
					keep[prev.Key()] = struct{}{}
				}
			}
		}
	}
	collect(h.undoStack)
	collect(h.redoStack)
	return keep
}

// Forward returns the forwarding records undo and redo replays resolve
// anchors with, allocating them so a replay can add to them.
func (h *History) Forward() crdt.SlotForwarding {
	if h.forward == nil {
		h.forward = make(crdt.SlotForwarding)
	}
	return h.forward
}

// ReconcileCreatedAt rewrites any stacked operation's createdAt or
// prevCreatedAt that still points at prevCreatedAt, replacing it with
// currCreatedAt. It mirrors History.reconcileCreatedAt in the JS SDK
// (history.ts:123-160).
//
// When undo/redo replaces an element under a fresh identity -- for
// example, an Add reverse restoring a removed array element acts as an
// UndoRemove and is given a new createdAt at execution time -- any other
// stacked operation that still targets the old identity must be updated to
// the new one, or it will target a tombstone (or a since-repurposed
// identity) the next time it runs.
func (h *History) ReconcileCreatedAt(prevCreatedAt, currCreatedAt *time.Ticket) {
	replace := func(stack [][]HistoryOperation) {
		// TODO(hackerwins): Optimize by indexing operations.
		for _, entries := range stack {
			for _, entry := range entries {
				switch op := entry.Op.(type) {
				case *operations.ArraySet:
					if op.CreatedAt() != nil && op.CreatedAt().Key() == prevCreatedAt.Key() {
						op.SetCreatedAt(currCreatedAt)
					}
				case *operations.Remove:
					if op.CreatedAt() != nil && op.CreatedAt().Key() == prevCreatedAt.Key() {
						op.SetCreatedAt(currCreatedAt)
					}
				case *operations.Move:
					if op.CreatedAt() != nil && op.CreatedAt().Key() == prevCreatedAt.Key() {
						op.SetCreatedAt(currCreatedAt)
					}
					if op.PrevCreatedAt() != nil && op.PrevCreatedAt().Key() == prevCreatedAt.Key() {
						op.SetPrevCreatedAt(currCreatedAt)
					}
				case *operations.Add:
					if op.PrevCreatedAt() != nil && op.PrevCreatedAt().Key() == prevCreatedAt.Key() {
						op.SetPrevCreatedAt(currCreatedAt)
					}
				}
			}
		}
	}
	replace(h.undoStack)
	replace(h.redoStack)
}

// ReconcileTextEdit rewrites the from/to positions of any stacked Edit
// operation targeting the given parent Text so it stays correct after a
// remote edit on that Text executes. It mirrors History.reconcileTextEdit in
// the JS SDK (history.ts:162-186).
func (h *History) ReconcileTextEdit(parentCreatedAt *time.Ticket, from, to, contentLen int) {
	replace := func(stack [][]HistoryOperation) {
		// TODO(hackerwins): Optimize by indexing operations.
		for _, entries := range stack {
			for _, entry := range entries {
				if edit, ok := entry.Op.(*operations.Edit); ok &&
					edit.ParentCreatedAt().Key() == parentCreatedAt.Key() {
					edit.ReconcileOperation(from, to, contentLen)
				}
			}
		}
	}
	replace(h.undoStack)
	replace(h.redoStack)
}

// ReconcileTreeEdit rewrites the fromIdx/toIdx of any stacked TreeEdit
// operation targeting the given parent Tree so it stays correct after a
// remote edit on that Tree executes. It mirrors History.reconcileTreeEdit in
// the JS SDK (history.ts:188-215).
func (h *History) ReconcileTreeEdit(parentCreatedAt *time.Ticket, from, to, contentSize int) {
	replace := func(stack [][]HistoryOperation) {
		// TODO(hackerwins): Optimize by indexing operations.
		for _, entries := range stack {
			for _, entry := range entries {
				if edit, ok := entry.Op.(*operations.TreeEdit); ok &&
					edit.ParentCreatedAt().Key() == parentCreatedAt.Key() {
					edit.ReconcileOperation(from, to, contentSize)
				}
			}
		}
	}
	replace(h.undoStack)
	replace(h.redoStack)
}
