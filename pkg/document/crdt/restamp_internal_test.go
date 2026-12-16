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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// TestRestampKeepsFirstSlot: an element another client made under the initial
// actor carries the ticket of a queued move. Its slot is keyed by its
// createdAt, which no one renames, so a restamp must leave it alone.
func TestRestampKeepsFirstSlot(t *testing.T) {
	actor := time.ActorID{1}
	at := func(lamport int64) *time.Ticket { return time.NewTicket(lamport, 1, time.InitialActorID) }
	prim := func(createdAt *time.Ticket) Element {
		elem, err := NewPrimitive("v", createdAt)
		require.NoError(t, err)
		return elem
	}

	obj := NewObject(NewElementRHT(), time.InitialTicket)
	moved := NewArray(NewRGATreeList(), at(1))
	foreign := NewArray(NewRGATreeList(), at(2))
	obj.Set("moved", moved)
	obj.Set("foreign", foreign)
	require.NoError(t, moved.Add(prim(at(3))))
	require.NoError(t, moved.Add(prim(at(4))))
	require.NoError(t, foreign.Add(prim(at(5))))
	_, _, err := moved.MoveAfter(at(4), at(3), at(5))
	require.NoError(t, err)

	to := at(5).SetActorID(actor)
	tickets := map[string]*time.Ticket{at(5).Key(): to}
	root := NewRoot(obj)
	root.Restamp(&Restamps{Executed: tickets, Moves: tickets})

	_, ok := foreign.elements.nodeMapByCreatedAt[at(5).Key()]
	assert.True(t, ok)
	assert.Equal(t, at(5).Key(), foreign.elements.last.createdAt.Key())

	entry := moved.elements.elementMapByCreatedAt[at(3).Key()]
	assert.Equal(t, to.Key(), entry.positionNode.createdAt.Key())
	assert.Equal(t, to.Key(), entry.posMovedAt.Key())
	assert.Equal(t, to.Key(), entry.elem.MovedAt().Key())
	assert.Same(t, entry.positionNode, moved.elements.nodeMapByCreatedAt[to.Key()])
	assert.NotContains(t, moved.elements.nodeMapByCreatedAt, at(5).Key())
	require.Len(t, entry.deadSlots, 1)
	assert.Equal(t, to.Key(), entry.deadSlots[0].removedAt.Key())
}

// TestRestampFilesGarbage: the dead slot of a restamped move stays registered
// for collection under its new identity, and a removal takes its new ticket.
func TestRestampFilesGarbage(t *testing.T) {
	actor := time.ActorID{1}
	at := func(lamport int64) *time.Ticket { return time.NewTicket(lamport, 1, time.InitialActorID) }

	obj := NewObject(NewElementRHT(), time.InitialTicket)
	arr := NewArray(NewRGATreeList(), at(1))
	obj.Set("arr", arr)
	for _, lamport := range []int64{2, 3} {
		elem, err := NewPrimitive("v", at(lamport))
		require.NoError(t, err)
		require.NoError(t, arr.Add(elem))
	}
	for _, lamport := range []int64{4, 5} {
		_, _, err := arr.MoveAfter(at(3), at(2), at(lamport))
		require.NoError(t, err)
	}
	removed, err := arr.DeleteByCreatedAt(at(3), at(6))
	require.NoError(t, err)

	s := &Restamps{Executed: map[string]*time.Ticket{}, Moves: map[string]*time.Ticket{}}
	for _, lamport := range []int64{4, 5, 6} {
		s.Executed[at(lamport).Key()] = at(lamport).SetActorID(actor)
	}
	for _, lamport := range []int64{4, 5} {
		s.Moves[at(lamport).Key()] = at(lamport).SetActorID(actor)
	}
	root := NewRoot(obj)
	before := len(root.gcNodePairMap)
	root.Restamp(s)

	assert.Equal(t, at(6).SetActorID(actor).Key(), removed.RemovedAt().Key())
	assert.Len(t, root.gcNodePairMap, before)
	for key, pair := range root.gcNodePairMap {
		assert.Equal(t, keyOf(pair), key)
	}
}
