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

	// anchorAt is the slot this replica saw the element in when it produced
	// the set, and so the slot the value is inserted after (Array.SetAnchor).
	// Nil means the element's first slot. Never encoded: a received or stored
	// ArraySet always means the first slot, on every SDK version, and a set
	// that needs another one goes out lowered (Lower).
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
	_ time.VersionVector,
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

	// Only the producer picks a slot. Update pins it before this runs; an undo
	// or redo replay pins it here, on the clone, which runs first, so the root
	// reuses it. A set that arrives without one resolves to the first slot
	// whatever its source or vector: stored changes and peers on other SDK
	// versions depend on that. The source alone does not tell a replay this
	// replica is producing from one it re-executes; the HistoryContext does.
	if source == OpSourceUndoRedo && o.anchorAt == nil && root.HistoryContext() != nil {
		o.anchorAt = obj.SetAnchor(o.createdAt, o.executedAt)
	}
	anchorAt := o.anchorAt
	if anchorAt == nil {
		anchorAt = o.createdAt
	}
	// The first slot of a moved element can be collected while the element
	// lives on (see Root.MarkNamedCollected and Array.HoldsSlot).
	if source == OpSourceReplay && !obj.HoldsSlot(anchorAt) {
		root.MarkNamedCollected()
	}
	if err := obj.InsertAfter(anchorAt, value, o.executedAt); err != nil {
		return ExecutionResult{}, err
	}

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

// Lower returns the operations that carry this set to other replicas.
//
// A set whose value goes after the element's first slot is sent as it is. Any
// other anchor has no field on the wire, and an SDK that ignored a new one
// would place the value elsewhere, so such a set is sent as what Execute does
// with it: an Add after the anchor and a Remove of the element, both at the
// set's own ticket. Every receiver builds the same slots and tombstones from
// the pair as this replica built from the set.
//
// The pair needs the value's createdAt to be the set's ticket, because some
// SDKs order an Add by the former and an ArraySet by the latter. Every set
// this SDK produces or replays holds that; one that does not is sent as is.
func (o *ArraySet) Lower() []Operation {
	if o.anchorAt == nil || o.anchorAt.Key() == o.createdAt.Key() ||
		o.value.CreatedAt().Key() != o.executedAt.Key() {
		return []Operation{o}
	}
	return []Operation{
		NewAdd(o.parentCreatedAt, o.anchorAt, o.value, o.executedAt),
		NewRemove(o.parentCreatedAt, o.createdAt, o.executedAt),
	}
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

// AnchorAt returns the slot this replica pinned for the set it produced, or
// nil when the set resolves to the element's first slot.
func (o *ArraySet) AnchorAt() *time.Ticket {
	return o.anchorAt
}

// SetAnchorAt pins the slot the value is inserted after. Only for the replica
// that produces the set; see Array.SetAnchor.
func (o *ArraySet) SetAnchorAt(anchorAt *time.Ticket) {
	o.anchorAt = anchorAt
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
