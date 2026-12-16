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
	gotime "time"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// TestLinkDeadSlotsLongChain pins that a snapshot load links an element's dead
// slots in time linear in their number. An element moved k times leaves k-1
// dead slots, each removed by the move that created the next one, so every
// slot reaches its owner only through the rest of the chain. Walking the
// chain again from each slot took seconds at this size.
func TestLinkDeadSlotsLongChain(t *testing.T) {
	const k = 16000
	actor, err := time.ActorIDFromHex("000000000000000000000001")
	require.NoError(t, err)

	l := NewRGATreeList()
	for i := 1; i < k; i++ {
		l.AddDeadPosition(time.NewTicket(int64(i+1), 0, actor), time.NewTicket(int64(i+2), 0, actor))
	}
	elem, err := NewPrimitive(1, time.NewTicket(1, 0, actor))
	require.NoError(t, err)
	pos := time.NewTicket(int64(k+1), 0, actor)
	require.NoError(t, l.AddMovedElement(elem, pos, pos))

	start := gotime.Now()
	l.LinkDeadSlots()
	took := gotime.Since(start)

	entry := l.elementMapByCreatedAt[elem.CreatedAt().Key()]
	require.Len(t, entry.deadSlots, k-1)
	for i, slot := range entry.deadSlots {
		require.Equal(t, int64(i+2), slot.createdAt.Lamport(), "dead slots keep list order")
		require.Same(t, entry, slot.owner)
	}
	require.Less(t, took, gotime.Second, "linking %d chained dead slots took %s", k-1, took)
}

// TestLinkDeadSlotsCycle: dead slots whose removedAt chain loops without
// reaching an element stay unowned, and linking terminates.
func TestLinkDeadSlotsCycle(t *testing.T) {
	actor, err := time.ActorIDFromHex("000000000000000000000001")
	require.NoError(t, err)
	tk := func(l int64) *time.Ticket { return time.NewTicket(l, 0, actor) }

	l := NewRGATreeList()
	l.AddDeadPosition(tk(2), tk(3))
	l.AddDeadPosition(tk(3), tk(4))
	l.AddDeadPosition(tk(4), tk(2))
	l.AddDeadPosition(tk(5), tk(3))
	elem, err := NewPrimitive(1, tk(1))
	require.NoError(t, err)
	require.NoError(t, l.AddMovedElement(elem, tk(6), tk(6)))

	l.LinkDeadSlots()
	for node := l.dummyHead.next; node != nil; node = node.next {
		if node.elementEntry == nil {
			require.Nil(t, node.owner, "slot %s", node.createdAt.Key())
		}
	}
	require.Empty(t, l.elementMapByCreatedAt[elem.CreatedAt().Key()].deadSlots)
}
