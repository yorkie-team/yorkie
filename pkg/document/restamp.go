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

// collectRestamps returns the restamps that giving the queued changes the given
// actor causes, or nil when there are none. It has to run before their actor is
// changed. See change.Change.SetActor for which operations take it.
//
// Only array operations are collected. An operation on an object member leaves
// no slot another one can name, and renaming its ticket here does harm: two
// documents that created one container hold it under one createdAt, and the
// replica whose container then wins has the loser take over its index. See
// "Plain SetActor" in docs/design/pre-attach-ticket-reissue.md.
func (d *InternalDocument) collectRestamps(actor time.ActorID) *crdt.Restamps {
	if actor == time.InitialActorID {
		return nil
	}

	var s *crdt.Restamps
	for _, c := range d.localChanges {
		for _, op := range c.Operations() {
			at := op.ExecutedAt()
			if at.ActorID() != time.InitialActorID || !isArrayOperation(op, d.root) {
				continue
			}
			if s == nil {
				s = &crdt.Restamps{
					Executed: make(map[string]*time.Ticket),
					Moves:    make(map[string]*time.Ticket),
				}
			}
			to := at.SetActorID(actor)
			s.Executed[at.Key()] = to
			if _, ok := op.(*operations.Move); ok {
				s.Moves[at.Key()] = to
			}
		}
	}
	return s
}

// isArrayOperation reports whether the given operation works on an array.
func isArrayOperation(op operations.Operation, root *crdt.Root) bool {
	switch op.(type) {
	case *operations.Add, *operations.Move, *operations.ArraySet:
		return true
	case *operations.Remove:
		_, ok := root.FindByCreatedAt(op.ParentCreatedAt()).(*crdt.Array)
		return ok
	}
	return false
}

// restamp makes the queue and the root follow the tickets SetActor rewrote.
func (d *InternalDocument) restamp(s *crdt.Restamps) {
	for _, c := range d.localChanges {
		for _, op := range c.Operations() {
			restampOperation(op, s, d.root)
		}
	}
	d.root.Restamp(s)
}

// restamp makes the stacked operations and the forwarding records follow the
// tickets SetActor rewrote.
func (h *History) restamp(s *crdt.Restamps, root *crdt.Root) {
	for _, stack := range [][][]HistoryOperation{h.undoStack, h.redoStack} {
		for _, entries := range stack {
			for _, entry := range entries {
				if entry.Op != nil {
					restampOperation(entry.Op, s, root)
				}
			}
		}
	}

	if len(h.forward) == 0 {
		return
	}
	forward := make(crdt.SlotForwarding, len(h.forward))
	for key, next := range h.forward {
		if to, ok := s.Moves[key]; ok {
			key = to.Key()
		}
		if next != nil {
			if to, ok := s.Moves[next.Key()]; ok {
				next = to
			}
		}
		forward[key] = next
	}
	h.forward = forward
}

// restampOperation rewrites the slots the given queued or stacked operation
// names, and the value it carries: a restored container brings the slots and
// the removals it held.
func restampOperation(op operations.Operation, s *crdt.Restamps, root *crdt.Root) {
	slot := func(at *time.Ticket) *time.Ticket {
		if at == nil {
			return nil
		}
		to, ok := s.Moves[at.Key()]
		if !ok {
			return at
		}
		// The first slot of an element keeps its key. See Restamps.
		if arr, ok := root.FindByCreatedAt(op.ParentCreatedAt()).(*crdt.Array); ok && arr.HoldsElement(at) {
			return at
		}
		return to
	}

	switch o := op.(type) {
	case *operations.Add:
		o.SetPrevCreatedAt(slot(o.PrevCreatedAt()))
		o.SetRestoredSlot(slot(o.RestoredSlot()))
		s.Element(o.Value())
	case *operations.Move:
		o.SetPrevCreatedAt(slot(o.PrevCreatedAt()))
		o.SetRestoredSlot(slot(o.RestoredSlot()))
	case *operations.ArraySet:
		o.SetAnchorAt(slot(o.AnchorAt()))
		s.Element(o.Value())
	case *operations.Set:
		s.Element(o.Value())
	}
}
