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

package crdt

import (
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// Restamps maps the tickets queued operations were executed with to the ones
// they are sent with once a document took its actor, by ticket key. Peers only
// ever see the latter, so what this replica recorded under the former has to
// follow. See "Plain SetActor" in docs/design/pre-attach-ticket-reissue.md.
type Restamps struct {
	// Executed holds the queued operations on arrays. An element records the
	// one that moved or removed it as its movedAt or removedAt. Left under the
	// old actor, a removal is covered by the minimum version vector at another
	// moment here than on the peers, and one side collects what the other may
	// still name.
	Executed map[string]*time.Ticket

	// Moves holds the queued moves alone. A move is the one array operation
	// whose ticket is also an identity: it keys the slot the move creates, and
	// later operations anchor on it. The slot of an inserted value is keyed by
	// the value's createdAt, which keeps its actor everywhere.
	Moves map[string]*time.Ticket
}

// Element restamps the given element and everything below it, removed elements
// included: an undo may still copy them.
func (s *Restamps) Element(elem Element) {
	s.restamp(elem)
	if container, ok := elem.(Container); ok {
		container.Descendants(func(child Element, _ Container) bool {
			s.restamp(child)
			return false
		})
	}
}

func (s *Restamps) restamp(elem Element) {
	if at := elem.MovedAt(); at != nil {
		if to, ok := s.Executed[at.Key()]; ok {
			elem.SetMovedAt(to)
		}
	}
	if at := elem.RemovedAt(); at != nil {
		if to, ok := s.Executed[at.Key()]; ok {
			elem.SetRemovedAt(to)
		}
	}
	if arr, ok := elem.(*Array); ok && len(s.Moves) > 0 {
		arr.elements.restampMoves(s.Moves)
	}
}

// restampMoves gives the slot of every restamped move its new identity, and
// rewrites what else names the move in this list: the position register of the
// element it placed, and the removal of the slots it left dead. The new ticket
// has the lamport and delimiter of the old one and an actor larger than the
// initial one, so the order of the slots stands.
//
// The first slot of an element is never renamed. It is keyed by the element's
// createdAt, and an element another client made under the initial actor can
// carry the ticket of a move made here.
func (a *RGATreeList) restampMoves(moves map[string]*time.Ticket) {
	for node := a.dummyHead.next; node != nil; node = node.next {
		key := node.createdAt.Key()
		if to, ok := moves[key]; ok {
			if _, isFirst := a.elementMapByCreatedAt[key]; !isFirst {
				delete(a.nodeMapByCreatedAt, key)
				node.createdAt = to
				a.nodeMapByCreatedAt[to.Key()] = node
			}
		}
		if node.removedAt != nil {
			if to, ok := moves[node.removedAt.Key()]; ok {
				node.removedAt = to
			}
		}
		if entry := node.elementEntry; entry != nil && entry.posMovedAt != nil {
			if to, ok := moves[entry.posMovedAt.Key()]; ok {
				entry.posMovedAt = to
			}
		}
	}
}

// Restamp restamps every element of this root, the removed ones a restored
// copy displaced from their container included, and files the registered slots
// under their new identity.
func (r *Root) Restamp(s *Restamps) {
	s.Element(r.object)
	for _, pair := range r.gcElementPairMap {
		s.Element(pair.elem)
	}

	if len(s.Moves) == 0 {
		return
	}
	var stale []gcPairKey
	for key, pair := range r.gcNodePairMap {
		if keyOf(pair) != key {
			stale = append(stale, key)
		}
	}
	for _, key := range stale {
		pair := r.gcNodePairMap[key]
		delete(r.gcNodePairMap, key)
		r.gcNodePairMap[keyOf(pair)] = pair
	}
}
