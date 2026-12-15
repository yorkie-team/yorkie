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

// TestHistoryAnchorWalksEachDeadSlotOnce: undoing a removal of n elements
// resolves n anchors that stand in one run of dead slots. The replay has to
// walk each of those slots once, not the whole run in front of every anchor.
// It counts the coverage checks instead of timing them: without the run fronts
// this takes about n*n/2.
func TestHistoryAnchorWalksEachDeadSlotOnce(t *testing.T) {
	const n = 400
	actor := time.ActorID{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	list := NewRGATreeList()
	var slots []*time.Ticket
	for i := range n {
		slot := time.NewTicket(1, uint32(i), actor)
		p, err := NewPrimitive(i, slot)
		require.NoError(t, err)
		require.NoError(t, list.Add(p))
		slots = append(slots, slot)
	}
	for i := range n {
		_, err := list.DeleteByCreatedAt(slots[n-1-i], time.NewTicket(2, uint32(i), actor))
		require.NoError(t, err)
	}

	checks := 0
	ctx := &HistoryContext{
		Forward: make(SlotForwarding),
		Covered: func(at *time.Ticket) bool {
			checks++
			return at.Lamport() <= 2
		},
	}
	// Restore the elements front to back, each behind the removed slot of the
	// element in front of it, as the reverse of the removals does.
	for i := range n {
		anchor := time.InitialTicket
		if i > 0 {
			anchor = slots[i-1]
		}
		resolved, ok, rewritten := list.ResolveHistoryAnchor(anchor, ctx, true)
		require.True(t, ok)
		require.Equal(t, i > 0, rewritten)

		placed := time.NewTicket(3, uint32(i), actor)
		p, err := NewPrimitive(i, placed)
		require.NoError(t, err)
		require.NoError(t, list.InsertAfter(resolved, p, placed))
		if rewritten {
			ctx.RecordHistoryPlacement(anchor, placed)
		}
	}

	var live []int32
	for _, node := range list.Nodes() {
		if !node.IsRemoved() {
			live = append(live, node.Element().(*Primitive).Value().(int32))
		}
	}
	require.Len(t, live, n)
	for i, v := range live {
		require.Equal(t, int32(i), v)
	}
	assert.Greater(t, checks, n, "the anchors must have been resolved")
	assert.LessOrEqual(t, checks, 4*n)
}
