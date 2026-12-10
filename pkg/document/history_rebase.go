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
//   - rebaseHistoryAnchors runs before every local collection and moves each
//     stacked Add and Move anchor to the nearest live slot at or before it.
//     A live slot is never collected, so the anchor stays resolvable here.
//   - historyResolver runs when an entry is replayed. It resolves each anchor
//     again, drops an operation whose target, anchor or parent array is gone
//     or dead, and turns an ArraySet on a moved element into a replace at its
//     current slot, as json.Array does for a fresh set.
//
// Lookups are scoped to the target array. A root-wide lookup can report an
// element that lives in another container under the same identity: the copy
// an undo of a removed nested array re-adds keeps its children's identities.
//
// Text and Tree reverse positions are not covered here; see the task notes on
// the GC anchor half of yorkie#2443.

// rebaseHistoryAnchors moves every stacked Array anchor to the nearest live
// slot at or before it, ahead of a collection that may purge the slot.
func (d *Document) rebaseHistoryAnchors() {
	for _, stack := range [][][]HistoryOperation{d.history.undoStack, d.history.redoStack} {
		for _, entries := range stack {
			for _, entry := range entries {
				switch op := entry.Op.(type) {
				case *operations.Add:
					if arr, ok := d.doc.root.FindByCreatedAt(op.ParentCreatedAt()).(*crdt.Array); ok {
						if prev, ok := arr.ResolveLiveAnchor(op.PrevCreatedAt()); ok {
							op.SetPrevCreatedAt(prev)
						}
					}
				case *operations.Move:
					if arr, ok := d.doc.root.FindByCreatedAt(op.ParentCreatedAt()).(*crdt.Array); ok {
						if prev, ok := arr.ResolveLiveAnchor(op.PrevCreatedAt()); ok {
							op.SetPrevCreatedAt(prev)
						}
					}
				}
			}
		}
	}
}

// historyResolver resolves stacked operations against the root they are about
// to be replayed on.
type historyResolver struct {
	root *crdt.Root

	// parents maps each element to its container, by element rather than by
	// identity so that copies sharing an identity stay apart. It is built on
	// first use: most replays touch no Array.
	parents map[crdt.Element]crdt.Container

	// replaces records, for an Add that stands in for an ArraySet, the
	// element the set replaces. The caller reconciles that identity to the
	// Add's new one, as it does for an ArraySet.
	replaces map[*operations.Add]*time.Ticket

	// renames lists, in order, the identities this replay has reissued, and
	// fresh holds the new ones. A later operation of the same replay that
	// names an old identity is pointed at its new one, as the stacks are by
	// History.ReconcileCreatedAt, and a fresh identity counts as live: this
	// replay creates it, so it is not in the root yet.
	renames [][2]*time.Ticket
	fresh   map[string]bool
}

// reissued records that this replay gave prev's element the identity curr.
func (r *historyResolver) reissued(prev, curr *time.Ticket) {
	r.renames = append(r.renames, [2]*time.Ticket{prev, curr})
	r.fresh[curr.Key()] = true
}

func (r *historyResolver) isFresh(createdAt *time.Ticket) bool {
	return createdAt != nil && r.fresh[createdAt.Key()]
}

// anchor resolves a stacked anchor to the nearest live slot at or before it.
func (r *historyResolver) anchor(arr *crdt.Array, prev *time.Ticket) (*time.Ticket, bool) {
	if r.isFresh(prev) {
		return prev, true
	}
	return arr.ResolveLiveAnchor(prev)
}

// liveTarget reports whether arr holds the target as a live element, or this
// replay creates it.
func (r *historyResolver) liveTarget(arr *crdt.Array, createdAt *time.Ticket) bool {
	return r.isFresh(createdAt) || arr.LiveElement(createdAt) != nil
}

func newHistoryResolver(root *crdt.Root) *historyResolver {
	return &historyResolver{
		root:     root,
		replaces: make(map[*operations.Add]*time.Ticket),
		fresh:    make(map[string]bool),
	}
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
		if r.isFresh(o.CreatedAt()) {
			// Created by this replay at its own slot, so it has not moved.
			break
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
