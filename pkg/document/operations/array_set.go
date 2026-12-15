/*
 * Copyright 2024 The Yorkie Authors. All rights reserved.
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

// ArraySet is an operation representing setting an element in Array.
type ArraySet struct {
	// parentCreatedAt is the creation time of the Array that executes ArraySet.
	parentCreatedAt *time.Ticket

	// createdAt is the creation time of the target element to set.
	createdAt *time.Ticket

	// value is an element set by the set_by_index operations.
	value crdt.Element

	// executedAt is the time the operation was executed.
	executedAt *time.Ticket

	// anchorAt is the slot the last Execute inserted the value after
	// (Array.SetAnchor). Local only, never encoded: History reconciles
	// stacked operations anchored on that slot to the new value.
	anchorAt *time.Ticket
}

// NewArraySet creates a new instance of ArraySet.
func NewArraySet(
	parentCreatedAt *time.Ticket,
	createdAt *time.Ticket,
	value crdt.Element,
	executedAt *time.Ticket,
) *ArraySet {
	return &ArraySet{
		parentCreatedAt: parentCreatedAt,
		createdAt:       createdAt,
		value:           value,
		executedAt:      executedAt,
	}
}

// Execute executes this operation on the given document(`root`).
func (o *ArraySet) Execute(
	root *crdt.Root,
	source OpSource,
	versionVector time.VersionVector,
) (ExecutionResult, error) {
	parent := root.FindByCreatedAt(o.parentCreatedAt)
	if source == OpSourceUndoRedo && parent == nil {
		return ExecutionResult{}, ErrOperationSkipped
	}
	obj, ok := parent.(*crdt.Array)
	if !ok {
		return ExecutionResult{}, ErrNotApplicableDataType
	}

	// An undo or redo replay must not name what a peer may have collected
	// (crdt.HistoryContext). A target this replica does not hold -- one it
	// collected, or one an earlier declined replay never restored -- is
	// skipped. A target that is removed, or under a removed ancestor, that a
	// peer may have collected is declined, keeping the reverse the set would
	// have pushed.
	if source == OpSourceUndoRedo {
		if !obj.HoldsElement(o.createdAt) {
			return ExecutionResult{}, ErrOperationSkipped
		}
		if previous := obj.GetByID(o.createdAt); root.RemovedInReplay(previous) {
			copied, err := previous.DeepCopy()
			if err != nil {
				return ExecutionResult{}, err
			}
			return ExecutionResult{
				Reverse:  NewArraySet(o.parentCreatedAt, o.value.CreatedAt(), copied, o.executedAt),
				Declined: true,
			}, nil
		}
	}

	// The reverse must be built from the value currently at this position
	// before it is overwritten below (array_set_operation.ts:75-76): it
	// restores that value, anchored on the new value's identity so it can
	// find it again.
	//
	// The lookup is scoped to this array, as JS's
	// `parentObject.getByID(this.createdAt)` is, rather than global to the
	// root: a root-wide lookup would happily report an element that lives in
	// some other container. When the array does not hold it there is no
	// reverse to build; the InsertAfter below then fails with the same
	// ErrChildNotFound it failed with before this operation grew a reverse,
	// since it resolves prevCreatedAt through the very same two maps.
	//
	// Skipped when the source discards the reverse (see OpSource.NeedsReverse,
	// and the same gate in Edit.Execute): on a remote apply or a server
	// replay the lookup and the DeepCopy are pure cost, and the copy's error
	// path could abort a change that applied fine before this operation grew
	// a reverse. The insert, the delete and the registration below stay
	// unconditional.
	var previousCopy crdt.Element
	if source.NeedsReverse() {
		if previous := obj.GetByID(o.createdAt); previous != nil {
			copied, err := previous.DeepCopy()
			if err != nil {
				return ExecutionResult{}, err
			}
			previousCopy = copied
		}
	}

	value, err := o.value.DeepCopy()
	if err != nil {
		return ExecutionResult{}, err
	}

	// The anchor is the slot the producer saw the element in, recovered from
	// the change's vector, not the element's first slot: once the element
	// moved, the first slot is one the producer has seen dead and a peer may
	// have collected it (see RGATreeList.SetAnchor).
	anchorAt := obj.SetAnchor(o.createdAt, versionVector, o.executedAt)
	if err := obj.InsertAfter(anchorAt, value, o.executedAt); err != nil {
		return ExecutionResult{}, err
	}
	o.anchorAt = anchorAt

	removed, err := obj.DeleteByCreatedAt(o.createdAt, o.executedAt)
	if err != nil {
		return ExecutionResult{}, err
	}

	root.RegisterElement(value, obj)

	// NOTE(hackerwins): The element this assignment displaced has to be
	// registered for collection. Discarding it left it charged to
	// docSize.Live with nothing able to reach it: ten ordinary `arr[i] = x`
	// assignments grew a one-integer document from {8,120} to {44,336} and
	// collection reported nothing to do. docSize is what the server enforces
	// against its size limit, so the growth is not merely cosmetic.
	//
	// The old TODO here said the two could not be told apart because they
	// share a createdAt. They do not: o.createdAt names the element being
	// displaced and value carries its own identity. A removal that lost to
	// one already recorded comes back nil and registers nothing.
	if removed != nil {
		root.RegisterRemovedElementPair(obj, removed)
	}

	if previousCopy == nil {
		return ExecutionResult{Observable: true}, nil
	}
	reverseOp := NewArraySet(o.parentCreatedAt, value.CreatedAt(), previousCopy, o.executedAt)
	return ExecutionResult{Reverse: reverseOp, Observable: true}, nil
}

// Value returns the value of this operation.
func (o *ArraySet) Value() crdt.Element {
	return o.value
}

// ParentCreatedAt returns the creation time of the Array.
func (o *ArraySet) ParentCreatedAt() *time.Ticket {
	return o.parentCreatedAt
}

// ExecutedAt returns execution time of this operation.
func (o *ArraySet) ExecutedAt() *time.Ticket {
	return o.executedAt
}

// SetActor sets the given actor to this operation.
func (o *ArraySet) SetActor(actorID time.ActorID) {
	o.executedAt = o.executedAt.SetActorID(actorID)
}

// SetExecutedAt sets the given execution time to this operation.
func (o *ArraySet) SetExecutedAt(executedAt *time.Ticket) {
	o.executedAt = executedAt
}

// AnchorAt returns the slot the last Execute inserted the value after, or nil
// before the operation ran.
func (o *ArraySet) AnchorAt() *time.Ticket {
	return o.anchorAt
}

// CreatedAt returns the creation time of the target element.
func (o *ArraySet) CreatedAt() *time.Ticket {
	return o.createdAt
}

// SetCreatedAt sets the creation time of the target element. Used by
// History.ReconcileCreatedAt when a stacked ArraySet still targets an
// element's previous createdAt after undo/redo replaced it with a fresh
// one.
func (o *ArraySet) SetCreatedAt(createdAt *time.Ticket) {
	o.createdAt = createdAt
}
