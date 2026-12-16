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
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// Move is an operation representing moving an element to an Array.
type Move struct {
	// parentCreatedAt is the creation time of the Array that executes Move.
	parentCreatedAt *time.Ticket

	// prevCreatedAt is the creation time of the previous element.
	prevCreatedAt *time.Ticket

	// createdAt is the creation time of the target element to move.
	createdAt *time.Ticket

	// executedAt is the time the operation was executed.
	executedAt *time.Ticket

	// restoredSlot is the slot the element held when the operation this one
	// reverses ran. It is local: peers get only the place this operation puts
	// the element in.
	restoredSlot *time.Ticket
}

// NewMove creates a new instance of Move.
func NewMove(
	parentCreatedAt *time.Ticket,
	prevCreatedAt *time.Ticket,
	createdAt *time.Ticket,
	executedAt *time.Ticket,
) *Move {
	return &Move{
		parentCreatedAt: parentCreatedAt,
		prevCreatedAt:   prevCreatedAt,
		createdAt:       createdAt,
		executedAt:      executedAt,
	}
}

// Execute executes this operation on the given document(`root`).
func (o *Move) Execute(root *crdt.Root, source OpSource, _ time.VersionVector) (ExecutionResult, error) {
	parent := root.FindByCreatedAt(o.parentCreatedAt)

	if source == OpSourceUndoRedo && parent == nil {
		return ExecutionResult{}, ErrOperationSkipped
	}

	obj, ok := parent.(*crdt.Array)
	if !ok {
		return ExecutionResult{}, ErrNotApplicableDataType
	}

	// An undo or redo replay must not name what a peer may have collected
	// (crdt.HistoryContext). A collected target is skipped; a target that is
	// removed, or under a removed ancestor, that a peer may have collected is
	// declined, keeping the reverse a move of it would have pushed; such an
	// anchor is resolved to the place it stood. See
	// crdt.RGATreeList.ResolveHistoryAnchor.
	var anchor *time.Ticket
	if source == OpSourceUndoRedo {
		if !obj.HoldsElement(o.createdAt) {
			return ExecutionResult{}, ErrOperationSkipped
		}
		if root.RemovedInReplay(obj.GetByID(o.createdAt)) {
			reverseOp, err := o.toReverseOperation(obj)
			if err != nil {
				return ExecutionResult{}, err
			}
			return ExecutionResult{Reverse: reverseOp, Declined: true}, nil
		}
		prev, ok, rewritten := obj.ResolveHistoryAnchor(o.prevCreatedAt, root.HistoryContext(), false)
		if !ok {
			return ExecutionResult{}, ErrOperationSkipped
		}
		if rewritten {
			anchor = o.prevCreatedAt
			o.prevCreatedAt = prev
		}
	}

	// The reverse must capture the target's current predecessor before
	// MoveAfter changes its position (move_operation.ts:80-81,110-119): it
	// moves the target back after whatever precedes it now.
	//
	// Skipped when the source discards the reverse (see OpSource.NeedsReverse,
	// and the same gate in Edit.Execute): on a remote apply or a server
	// replay the FindPrevCreatedAt lookup is pure cost, and its error path
	// could abort a change that applied fine before this operation grew a
	// reverse. The move and its GC bookkeeping below stay unconditional.
	var reverseOp Operation
	if source.NeedsReverse() {
		var err error
		if reverseOp, err = o.toReverseOperation(obj); err != nil {
			return ExecutionResult{}, err
		}
	}

	deadNode, diff, err := obj.MoveAfter(o.prevCreatedAt, o.createdAt, o.executedAt)
	if err != nil {
		return ExecutionResult{}, err
	}
	if anchor != nil {
		root.HistoryContext().RecordHistoryPlacement(anchor, o.executedAt)
	}

	// The movedAt ticket MoveAfter stamps on the element, which the element's
	// MetaSize counts and a rebuild therefore charges. Only the first move of
	// an element reports anything here.
	//
	// Which ledger it lands in is the element's, not the move's: a move can be
	// applied to an element that is already a tombstone (remove and move
	// concurrently, and MoveAfter stamps either way), and a rebuild charges a
	// tombstone to GC. See Root.AccMovedElement.
	root.AccMovedElement(obj.GetByID(o.createdAt), diff)

	if deadNode != nil {
		// A dead position node holds no element, so Array.DataSize never
		// counted it into Live -- GCOnlySize is how a pair says "add to GC,
		// take nothing out of Live". See Root.RegisterGCPair.
		gcSize := deadNode.DataSize()
		root.RegisterGCPair(crdt.GCPair{
			Parent:     obj.RGATreeList(),
			Child:      deadNode,
			GCOnlySize: &gcSize,
		})
	}

	return ExecutionResult{Reverse: reverseOp, Observable: true}, nil
}

// toReverseOperation returns the move that puts the target back where it is now.
func (o *Move) toReverseOperation(array *crdt.Array) (Operation, error) {
	prevCreatedAt, err := array.FindPrevCreatedAt(o.createdAt)
	if err != nil {
		return nil, err
	}
	slot, err := array.PosCreatedAt(o.createdAt)
	if err != nil {
		return nil, err
	}
	reverseOp := NewMove(o.parentCreatedAt, prevCreatedAt, o.createdAt, o.executedAt)
	reverseOp.SetRestoredSlot(slot)
	return reverseOp, nil
}

// RestoredSlot returns the slot this operation brings back, or nil when it does
// not reverse another one.
func (o *Move) RestoredSlot() *time.Ticket {
	return o.restoredSlot
}

// SetRestoredSlot records the slot the element held before the operation that
// this one reverses.
func (o *Move) SetRestoredSlot(slot *time.Ticket) {
	o.restoredSlot = slot
}

// CreatedAt returns the creation time of the target element.
func (o *Move) CreatedAt() *time.Ticket {
	return o.createdAt
}

// SetCreatedAt sets the creation time of the target element. Used by
// History.ReconcileCreatedAt when a stacked Move still targets an
// element's previous createdAt after undo/redo replaced it with a fresh
// one.
func (o *Move) SetCreatedAt(createdAt *time.Ticket) {
	o.createdAt = createdAt
}

// ParentCreatedAt returns the creation time of the Array.
func (o *Move) ParentCreatedAt() *time.Ticket {
	return o.parentCreatedAt
}

// ExecutedAt returns execution time of this operation.
func (o *Move) ExecutedAt() *time.Ticket {
	return o.executedAt
}

// SetActor sets the given actor to this operation.
func (o *Move) SetActor(actorID time.ActorID) {
	o.executedAt = o.executedAt.SetActorID(actorID)
}

// SetExecutedAt sets the given execution time to this operation.
func (o *Move) SetExecutedAt(executedAt *time.Ticket) {
	o.executedAt = executedAt
}

// PrevCreatedAt returns the creation time of previous element.
func (o *Move) PrevCreatedAt() *time.Ticket {
	return o.prevCreatedAt
}

// SetPrevCreatedAt sets the creation time of the previous element. Used by
// History.ReconcileCreatedAt when a stacked Move still anchors on an
// element's previous createdAt after undo/redo replaced it with a fresh
// one.
func (o *Move) SetPrevCreatedAt(prevCreatedAt *time.Ticket) {
	o.prevCreatedAt = prevCreatedAt
}
