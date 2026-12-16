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

// TestHistorySlotCoveredByAnyNewerMove pins the coverage a replay uses for a
// slot left dead by moves. Replicas record different moves as such a slot's
// removedAt: the one that beat it on arrival there. A replica that applied
// move m4 before m5 records m5 and may purge the slot once m5 is covered,
// while this replica applied m4 last, as a loser, and recorded m6. A replay
// here must not name the slot once m5 is covered, though its own record m6
// is not.
func TestHistorySlotCoveredByAnyNewerMove(t *testing.T) {
	actor := func(b byte) time.ActorID { return time.ActorID{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, b} }
	tA := time.NewTicket(1, 1, actor(1))
	tB := time.NewTicket(1, 2, actor(1))
	tC := time.NewTicket(1, 3, actor(1))
	m4 := time.NewTicket(4, 1, actor(2))
	m5 := time.NewTicket(5, 1, actor(3))
	m6 := time.NewTicket(6, 1, actor(4))

	list := NewRGATreeList()
	for _, tk := range []*time.Ticket{tA, tB, tC} {
		p, err := NewPrimitive(tk.Key(), tk)
		require.NoError(t, err)
		require.NoError(t, list.Add(p))
	}
	_, _, err := list.MoveAfter(tC, tA, m5)
	require.NoError(t, err)
	_, _, err = list.MoveAfter(time.InitialTicket, tA, m6)
	require.NoError(t, err)
	_, _, err = list.MoveAfter(tB, tA, m4) // loses to m6 on arrival
	require.NoError(t, err)

	slot := list.nodeMapByCreatedAt[m4.Key()]
	require.NotNil(t, slot)
	require.True(t, slot.IsRemoved())
	assert.Equal(t, m6.Key(), slot.removedAt.Key())

	ctx := &HistoryContext{Covered: func(at *time.Ticket) bool { return at.Key() == m5.Key() }}
	assert.False(t, ctx.covered(slot.deadAt()), "own record is not covered")
	assert.True(t, ctx.slotCovered(slot), "a newer move of the owner is covered")

	resolved, ok, rewritten := list.ResolveHistoryAnchor(m4, ctx, false)
	assert.True(t, ok)
	assert.True(t, rewritten)
	assert.Equal(t, tB.Key(), resolved.Key())
}

// TestHistorySlotCoveredAfterOwnerPurged: the element can be collected before
// the slots it left. A copy of the list must judge those slots as the original
// does, and so must a copy of the copy.
func TestHistorySlotCoveredAfterOwnerPurged(t *testing.T) {
	actor := func(b byte) time.ActorID { return time.ActorID{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, b} }
	tA := time.NewTicket(1, 1, actor(1))
	tB := time.NewTicket(1, 2, actor(1))
	m4 := time.NewTicket(4, 1, actor(2))
	m5 := time.NewTicket(5, 1, actor(3))
	m6 := time.NewTicket(6, 1, actor(4))
	removal := time.NewTicket(2, 1, actor(5))

	list := NewRGATreeList()
	for _, tk := range []*time.Ticket{tA, tB} {
		p, err := NewPrimitive(tk.Key(), tk)
		require.NoError(t, err)
		require.NoError(t, list.Add(p))
	}
	for _, move := range []*time.Ticket{m5, m6, m4} {
		_, _, err := list.MoveAfter(tB, tA, move)
		require.NoError(t, err)
	}
	node, err := list.DeleteByCreatedAt(tA, removal)
	require.NoError(t, err)
	require.NoError(t, list.purge(node.Element()))

	original := NewArray(list, time.InitialTicket)
	copied, err := original.DeepCopy()
	require.NoError(t, err)
	copiedTwice, err := copied.DeepCopy()
	require.NoError(t, err)

	for _, covered := range []*time.Ticket{m5, m6} {
		ctx := func() *HistoryContext {
			return &HistoryContext{Covered: func(at *time.Ticket) bool { return at.Key() == covered.Key() }}
		}
		want, ok, rewritten := original.ResolveHistoryAnchor(m4, ctx(), false)
		require.True(t, ok)
		require.True(t, rewritten)
		for _, arr := range []Element{copied, copiedTwice} {
			got, ok, _ := arr.(*Array).ResolveHistoryAnchor(m4, ctx(), false)
			require.True(t, ok)
			assert.Equal(t, want.Key(), got.Key(), "covered %s", covered.Key())
		}
	}
}
