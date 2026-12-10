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
	"errors"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// This file keeps the undo and redo stacks inside the producer rule of
// docs/design/garbage-collection.md: once this replica has seen a node dead,
// no operation it produces names that node, and an operation replayed from
// the history stack is one it produces. A stacked Array operation was built
// against the document as it was then, so its anchor, its target or its
// parent array may have died since, and a peer whose vector covers that
// removal may already have collected it.
//
// Two steps keep it out of reach:
//
//   - rebaseHistoryAnchors runs around every local collection. An Add or Move
//     anchor whose slot the collection purges is moved to the nearest slot
//     at or before it that is live, or that an earlier Add of the same entry
//     re-adds. Neither is collected: a live slot is not removed, and the
//     replay points a re-added identity at the copy it creates. An anchor
//     the collection keeps is left where it is, dead or not.
//   - historyResolver runs when an entry is replayed. It resolves each
//     operation against the clone after the operations before it in the
//     entry have run there: it resolves each anchor again, drops an operation
//     whose target, anchor or parent array is gone or dead, and turns an
//     ArraySet on a moved element into a replace at its current slot, as
//     json.Array does for a fresh set.
//
// Both steps keep as much of the entry's own order as they can. Operations
// of one entry are often anchored on each other: an undo of two removals
// re-adds the second after the copy of the first, and an undo of two moves
// puts the second after the slot the first one vacated. Walking an anchor
// back to a live slot early, before the operations ahead of it have run or
// while its slot is still held, lands it on the wrong side of them.
//
// Lookups are scoped to the target array. A root-wide lookup can report an
// element that lives in another container under the same identity: the copy
// an undo of a removed nested array re-adds keeps its children's identities.
//
// Text and Tree reverse positions are not covered here; see the task notes on
// the GC anchor half of yorkie#2443.

// historyAnchor is a stacked anchor rebaseHistoryAnchors moves when the
// collection purges its slot.
type historyAnchor struct {
	op interface {
		PrevCreatedAt() *time.Ticket
		SetPrevCreatedAt(*time.Ticket)
	}
	arr  *crdt.Array
	slot *time.Ticket
}

// rebaseHistoryAnchors runs before a local collection, while every slot the
// stacks name is still held, and returns the step to run after it. That step
// moves each stacked Array anchor whose slot the collection purged to the
// slot found here, and leaves every other anchor alone.
func (d *Document) rebaseHistoryAnchors() func() {
	var pending []historyAnchor
	for _, stack := range [][][]HistoryOperation{d.history.undoStack, d.history.redoStack} {
		for _, entries := range stack {
			// readded holds the identities an earlier Add of this entry
			// re-adds. Its replay renames them to the copies it creates.
			readded := make(map[string]bool)
			for _, entry := range entries {
				var anchored historyAnchor
				var parent *time.Ticket
				switch op := entry.Op.(type) {
				case *operations.Add:
					anchored.op, parent = op, op.ParentCreatedAt()
				case *operations.Move:
					anchored.op, parent = op, op.ParentCreatedAt()
				default:
					continue
				}

				prev := anchored.op.PrevCreatedAt()
				arr, ok := d.doc.root.FindByCreatedAt(parent).(*crdt.Array)
				if ok && !readded[prev.Key()] {
					slot, ok := arr.ResolveAnchor(prev, func(pos *time.Ticket) bool {
						return readded[pos.Key()]
					})
					if ok && slot.Compare(prev) != 0 {
						anchored.arr, anchored.slot = arr, slot
						pending = append(pending, anchored)
					}
				}

				if add, ok := entry.Op.(*operations.Add); ok {
					readded[add.Value().CreatedAt().Key()] = true
				}
			}
		}
	}

	return func() {
		for _, p := range pending {
			if _, held := p.arr.ResolveLiveAnchor(p.op.PrevCreatedAt()); !held {
				p.op.SetPrevCreatedAt(p.slot)
			}
		}
	}
}

// historyResolver resolves the operations of one replayed entry, each against
// the root after the ones before it have run there.
type historyResolver struct {
	root *crdt.Root

	// parents maps each element to its container, by element rather than by
	// identity so that copies sharing an identity stay apart. It is built on
	// first use, as most replays touch no Array, and dropped when an
	// operation that may add a container runs.
	parents map[crdt.Element]crdt.Container

	// replaces records, for an Add that stands in for an ArraySet, the
	// element the set replaces. The caller reconciles that identity to the
	// Add's new one, as it does for an ArraySet.
	replaces map[*operations.Add]*time.Ticket

	// renames lists, in order, the identities this replay has reissued. A
	// later operation of the same replay that names an old identity is
	// pointed at its new one, as the stacks are by
	// History.ReconcileCreatedAt.
	renames [][2]*time.Ticket
}

// reissued records that this replay gave prev's element the identity curr.
func (r *historyResolver) reissued(prev, curr *time.Ticket) {
	r.renames = append(r.renames, [2]*time.Ticket{prev, curr})
}

// anchor resolves a stacked anchor to the nearest live slot at or before it.
func (r *historyResolver) anchor(arr *crdt.Array, prev *time.Ticket) (*time.Ticket, bool) {
	return arr.ResolveLiveAnchor(prev)
}

// liveTarget reports whether arr holds the target as a live element.
func (r *historyResolver) liveTarget(arr *crdt.Array, createdAt *time.Ticket) bool {
	return arr.LiveElement(createdAt) != nil
}

// newHistoryResolver returns a resolver that resolves and runs operations on
// root, the clone.
func newHistoryResolver(root *crdt.Root) *historyResolver {
	return &historyResolver{
		root:     root,
		replaces: make(map[*operations.Add]*time.Ticket),
	}
}

// execute runs a staged operation on the resolver's root, so that the next
// operation of the entry is resolved against what this one leaves. vector is
// the version vector of the change the replay builds, which Change.Execute
// runs it with on the document root. An operation that declines to run is
// skipped, as Change.Execute skips it.
func (r *historyResolver) execute(op operations.Operation, vector time.VersionVector) error {
	if _, err := op.Execute(r.root, operations.OpSourceUndoRedo, vector); err != nil &&
		!errors.Is(err, operations.ErrOperationSkipped) {
		return err
	}

	switch op.(type) {
	case *operations.Add, *operations.Set, *operations.ArraySet:
		r.parents = nil
	}
	return nil
}

// resolve returns the operations to replay in place of op: op itself with its
// anchor resolved again, nothing when op names something gone or dead, or an
// Add and a Remove for an ArraySet on a moved element.
func (r *historyResolver) resolve(op operations.Operation) []operations.Operation {
	for _, rename := range r.renames {
		reconcileOpCreatedAt(op, rename[0], rename[1])
	}

	switch o := op.(type) {
	case *operations.Add:
		arr := r.liveArray(o.ParentCreatedAt())
		if arr == nil {
			return nil
		}
		prev, ok := r.anchor(arr, o.PrevCreatedAt())
		if !ok {
			return nil
		}
		o.SetPrevCreatedAt(prev)
	case *operations.Move:
		arr := r.liveArray(o.ParentCreatedAt())
		if arr == nil || !r.liveTarget(arr, o.CreatedAt()) {
			return nil
		}
		prev, ok := r.anchor(arr, o.PrevCreatedAt())
		if !ok {
			return nil
		}
		o.SetPrevCreatedAt(prev)
	case *operations.ArraySet:
		arr := r.liveArray(o.ParentCreatedAt())
		if arr == nil || !r.liveTarget(arr, o.CreatedAt()) {
			return nil
		}
		pos, err := arr.PosCreatedAt(o.CreatedAt())
		if err != nil {
			return nil
		}
		if pos.Compare(o.CreatedAt()) != 0 {
			add := operations.NewAdd(o.ParentCreatedAt(), pos, o.Value(), nil)
			r.replaces[add] = o.CreatedAt()
			return []operations.Operation{
				add,
				operations.NewRemove(o.ParentCreatedAt(), o.CreatedAt(), nil),
			}
		}
	case *operations.Remove:
		// A Remove whose parent was collected cannot run, and one in an Array
		// must not name a dead parent or target. Removed ancestors of other
		// containers are skipped by Remove.Execute itself.
		parent := r.root.FindByCreatedAt(o.ParentCreatedAt())
		if parent == nil {
			return nil
		}
		if _, ok := parent.(*crdt.Array); ok {
			arr := r.liveArray(o.ParentCreatedAt())
			if arr == nil || !r.liveTarget(arr, o.CreatedAt()) {
				return nil
			}
		}
	}
	return []operations.Operation{op}
}

// liveArray returns the array of the given identity when neither it nor any
// of its ancestors is removed.
func (r *historyResolver) liveArray(createdAt *time.Ticket) *crdt.Array {
	arr, ok := r.root.FindByCreatedAt(createdAt).(*crdt.Array)
	if !ok || arr == nil {
		return nil
	}

	if r.parents == nil {
		r.parents = make(map[crdt.Element]crdt.Container)
		r.root.Object().Descendants(func(elem crdt.Element, parent crdt.Container) bool {
			r.parents[elem] = parent
			return false
		})
	}

	top := crdt.Element(r.root.Object())
	var elem crdt.Element = arr
	for elem != top {
		if elem.RemovedAt() != nil {
			return nil
		}
		parent, ok := r.parents[elem]
		if !ok {
			return nil
		}
		elem = parent
	}
	return arr
}
