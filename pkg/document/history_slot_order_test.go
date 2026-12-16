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

package document_test

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// These tests pin the order in which undos bring elements back when a peer
// removed the elements they are anchored on. The order must not depend on
// whether this replica reported those removals or collected them.

func slotOrderInit(values ...string) func(r *json.Object) {
	return func(r *json.Object) { r.SetNewArray("arr").AddString(values...) }
}

// TestUndoOrderTwoAnchorsInOneRun: e1 and e2 come back behind B, which puts
// both in front of the dead run K, B. eK, anchored on K, belongs in front of
// them, not between them.
func TestUndoOrderTwoAnchorsInOneRun(t *testing.T) {
	for _, gc := range []bool{false, true} {
		srv, a, b, c := prTrio(t, slotOrderInit("P", "K", "eK", "B", "e1", "e2", "Q"))
		for _, i := range []int{2, 3, 3} {
			prUpdate(t, a, func(arr *json.Array) { arr.Delete(i) })
		}
		prSync(t, srv, gc, a, b)
		prUpdate(t, b, func(arr *json.Array) {
			arr.Delete(1)
			arr.Delete(1)
		})
		prSync(t, srv, gc, b, a, a, c, b, a)
		for range 3 {
			require.NoError(t, a.doc.Undo())
		}
		require.Equal(t, `["P","eK","e1","e2","Q"]`, prArr(a), "gc=%v", gc)
		prDeliver(t, srv, a, b, c)
	}
}

// TestUndoOrderThreeAnchorsInOneRun: once e2 is back, the place of K2 moves in
// front of it, and the place of K1, which stood in front of K2, moves along.
func TestUndoOrderThreeAnchorsInOneRun(t *testing.T) {
	for _, gc := range []bool{false, true} {
		srv, a, b, c := prTrio(t, slotOrderInit("P", "K1", "e1", "K2", "e2", "B", "e3", "Q"))
		for _, i := range []int{2, 3, 4} {
			prUpdate(t, a, func(arr *json.Array) { arr.Delete(i) })
		}
		prSync(t, srv, gc, a, b)
		prUpdate(t, b, func(arr *json.Array) {
			arr.Delete(1)
			arr.Delete(1)
			arr.Delete(1)
		})
		prSync(t, srv, gc, b, a, a, c, b, a)
		for range 3 {
			require.NoError(t, a.doc.Undo())
		}
		require.Equal(t, `["P","e1","e2","e3","Q"]`, prArr(a), "gc=%v", gc)
		prDeliver(t, srv, a, b, c)
	}
}

// TestUndoOrderCollectedTogether: A and B are collected in one pass, in no
// particular order.
func TestUndoOrderCollectedTogether(t *testing.T) {
	for range 10 {
		srv, a, b, c := prTrio(t, slotOrderInit("P", "A", "eA", "B", "eB", "Q"))
		prUpdate(t, a, func(arr *json.Array) { arr.Delete(2) })
		prUpdate(t, a, func(arr *json.Array) { arr.Delete(3) })
		prSync(t, srv, true, a, b)
		prUpdate(t, b, func(arr *json.Array) {
			arr.Delete(1)
			arr.Delete(1)
		})
		prSync(t, srv, true, b, a, c, b, a, c, b, a)
		require.Zero(t, a.doc.GarbageLen())
		require.NoError(t, a.doc.Undo())
		require.NoError(t, a.doc.Undo())
		require.Equal(t, `["P","eA","eB","Q"]`, prArr(a))
		prDeliver(t, srv, a, b, c)
	}
}

// TestUndoOrderCollectedBeforeNext: A is collected while B, the slot it stood
// in front of, stays. Once eB is back, nothing names B any more, but A still
// has to find its place in front of eB.
func TestUndoOrderCollectedBeforeNext(t *testing.T) {
	srv, a, b, c := prTrio(t, slotOrderInit("P", "A", "eA", "B", "eB", "Q"))
	prUpdate(t, a, func(arr *json.Array) { arr.Delete(2) })
	prSync(t, srv, true, a, b)
	prUpdate(t, b, func(arr *json.Array) { arr.Delete(1) })
	prSync(t, srv, true, b, a, c, b, a, c, b, a)
	require.Zero(t, a.doc.GarbageLen())

	prUpdate(t, a, func(arr *json.Array) { arr.Delete(2) })
	prSync(t, srv, false, a, b)
	prUpdate(t, b, func(arr *json.Array) { arr.Delete(1) })
	prSync(t, srv, false, b, a, a)
	require.NoError(t, a.doc.Undo())
	require.NoError(t, a.doc.Undo())
	require.Equal(t, `["P","eA","eB","Q"]`, prArr(a))
	prDeliver(t, srv, a, b, c)
}

// TestUndoAfterPlacedSlotCollected: e1 and e2 both stood behind m's slot. The
// first undo puts e2 in front of that slot, dead by then; b moves e2 away, and
// one pass collects both slots. If e2's goes first, m's slot is what follows
// it, although m's place is in front of e2's. The second undo still has to
// find a place.
func TestUndoAfterPlacedSlotCollected(t *testing.T) {
	for range 40 {
		srv, a, b, c := prTrio(t, slotOrderInit("P", "m", "e1", "e2", "Q"))
		// Put m on a slot of a move, which is collected like any other slot.
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(4, 1) })
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(0, 4) })
		require.NoError(t, srv.syncAll(3, true, a, b, c))
		require.Zero(t, a.doc.GarbageLen())
		require.NoError(t, a.doc.ClearHistory())

		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(4, 2) })
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(3, 2) })
		require.Equal(t, `["P","m","Q","e2","e1"]`, prArr(a))
		prSync(t, srv, true, a, b)
		prUpdate(t, b, func(arr *json.Array) { arr.MoveAfterByIndex(4, 1) })
		prSync(t, srv, true, b, a)
		a.doc.CreateChangePack()
		require.NoError(t, a.doc.Undo())
		require.Equal(t, `["P","e2","Q","e1","m"]`, prArr(a))

		prSync(t, srv, true, a, b)
		prUpdate(t, b, func(arr *json.Array) { arr.MoveAfterByIndex(4, 1) })
		prSync(t, srv, true, b, c, a, b, c, a, b, c, a)
		require.Zero(t, a.doc.GarbageLen())
		require.Equal(t, `["P","Q","e1","m","e2"]`, prArr(a))

		require.NoError(t, a.doc.Undo())
		require.Equal(t, `["P","e1","Q","m","e2"]`, prArr(a))
		prDeliver(t, srv, a, b, c)
	}
}

// How far a got with the peer's changes when it undoes.
const (
	slotsReceived  = iota // a received the removals and reported nothing
	slotsReported         // a also reported them, so a peer may collect them
	slotsCollected        // a collected them
)

// runSlotOrder has a delete and insert, b remove or move elements, and a undo
// and redo, and returns what a showed after each undo and redo.
func runSlotOrder(t *testing.T, seed int64, stage int, moves bool) []string {
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // seeded so a failing seed reproduces
	gc := stage == slotsCollected
	srv, a, b, c := prTrio(t, slotOrderInit("a", "b", "c", "d", "e", "f", "g", "h", "i", "j"))
	require.NoError(t, a.doc.ClearHistory())

	for i := range 2 + rnd.Intn(4) {
		prUpdate(t, a, func(arr *json.Array) {
			if at := rnd.Intn(arr.Len()); rnd.Intn(3) > 0 {
				arr.Delete(at)
			} else {
				arr.InsertStringAfter(at, fmt.Sprintf("v%d", i))
			}
		})
	}
	prSync(t, srv, gc, a, b)
	for range 1 + rnd.Intn(4) {
		prUpdate(t, b, func(arr *json.Array) {
			i, j := rnd.Intn(arr.Len()), rnd.Intn(arr.Len())
			if moves && i != j && rnd.Intn(4) == 0 {
				arr.MoveAfterByIndex(i, j)
			} else {
				arr.Delete(i)
			}
		})
	}
	prSync(t, srv, gc, b, a)
	if stage != slotsReceived {
		a.doc.CreateChangePack()
	}
	if gc {
		prSync(t, srv, gc, c, b, a, c, b, a)
	}

	var states []string
	for _, n := range []int{1 + rnd.Intn(5), rnd.Intn(3), rnd.Intn(5)} {
		replay := a.doc.Undo
		if len(states) > 0 && rnd.Intn(2) == 0 {
			replay = a.doc.Redo
		}
		for range n {
			require.NoError(t, replay())
			states = append(states, prArr(a))
		}
	}
	return states
}

// TestUndoOrderFuzz compares every state after an undo or redo with the one a
// replica that reported nothing shows, which still names the dead slots.
func TestUndoOrderFuzz(t *testing.T) {
	for seed := range int64(1000) {
		for _, moves := range []bool{false, true} {
			want := runSlotOrder(t, seed, slotsReceived, moves)
			require.Equal(t, want, runSlotOrder(t, seed, slotsReported, moves), "seed=%d moves=%v", seed, moves)
		}
		// An insert anchored on a moved element whose first slot is collected
		// goes behind the element instead, so moves are left out here.
		want := runSlotOrder(t, seed, slotsReceived, false)
		require.Equal(t, want, runSlotOrder(t, seed, slotsCollected, false), "seed=%d collected", seed)
	}
}
