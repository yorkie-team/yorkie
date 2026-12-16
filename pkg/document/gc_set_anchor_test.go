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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// These tests pin the set anchor for K2: a producer inserts the value after
// the slot it sees the element in, and names that slot on the wire, instead of
// the element's first slot. Once the element moved, the first slot is one the
// producer has seen dead, and a peer may already have collected it.

// TestSetAnchorAfterPeersCollectedTheFirstSlot is the K2 window: "a" moves,
// peers collect its first slot while the mover still holds it, then the mover
// sets the moved element. Every replica must agree, and the value lands where
// the element is, not at its first slot.
func TestSetAnchorAfterPeersCollectedTheFirstSlot(t *testing.T) {
	srv, a, b, c := prTrio(t, prABC)
	prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
	prSync(t, srv, true, a, b, c, b, c)
	require.Equal(t, `["b","c","a"]`, prArr(c))
	require.Zero(t, c.doc.GarbageLen(), "c must have collected the first slot")
	require.Positive(t, a.doc.GarbageLen(), "a must hold the first slot uncollected")

	prUpdate(t, a, func(arr *json.Array) { arr.SetInteger(2, 7) })
	require.Equal(t, `["b","c",7]`, prArr(a))
	prDeliver(t, srv, a, b, c)
	require.Equal(t, `["b","c",7]`, prArr(c))
}

// TestSetAnchorConcurrentWithMove: a set whose producer has not seen a
// concurrent move still lands where the producer saw the element, with
// collection on and off alike.
func TestSetAnchorConcurrentWithMove(t *testing.T) {
	run := func(gc bool) (string, int) {
		srv, a, b, c := prTrio(t, prABC)
		// "a" moved once, seen by everyone.
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(1, 0) })
		prSync(t, srv, gc, a, b, c, a, b, c)
		require.Equal(t, `["b","a","c"]`, prArr(b))

		// a moves it again while b sets it without seeing that move.
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 1) })
		prUpdate(t, b, func(arr *json.Array) { arr.SetInteger(1, 7) })
		prSync(t, srv, gc, a, c, b, a, c, b, a, c)
		require.Equal(t, prArr(a), prArr(b))
		require.Equal(t, prArr(a), prArr(c))
		return prArr(a), a.doc.GarbageLen() + b.doc.GarbageLen() + c.doc.GarbageLen()
	}
	arrOff, garbageOff := run(false)
	arrOn, garbageOn := run(true)
	require.Equal(t, `["b",7,"c"]`, arrOff)
	require.Equal(t, arrOff, arrOn)
	require.Less(t, garbageOn, garbageOff, "the gc run must have collected some slots")
}

// TestSetAnchorSlotSurvivesCollectedSnapshot: a snapshot taken after collection
// still holds the slot an in-flight set names, so a replica loaded from it
// places the set as every other replica does. The slot is one the producer saw
// live, so the move that killed it is not in any minVV yet.
func TestSetAnchorSlotSurvivesCollectedSnapshot(t *testing.T) {
	srv, a, b, c := prTrio(t, prABC)
	// "a" moves to the end. Everyone sees it and collects its first slot.
	prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
	prSync(t, srv, true, a, b, c, a, b, c)
	require.Zero(t, c.doc.GarbageLen(), "the first slot must be collected")

	// b sets it there. The set is in flight while a moves "a" to the front,
	// which kills the slot the set names on a and c.
	prUpdate(t, b, func(arr *json.Array) { arr.SetInteger(2, 7) })
	prUpdate(t, a, func(arr *json.Array) { arr.MoveFront(arr.Get(2).CreatedAt()) })
	prSync(t, srv, true, a, c, a, c, a, c)
	require.Equal(t, `["a","b","c"]`, prArr(c))

	loaded := snapshotReader(t, c.doc)
	d := &advClient{doc: loaded, id: loaded.ActorID(), cursor: c.cursor}
	prSync(t, srv, true, b, a, c, d, b, a, c, d)
	for _, reader := range []*advClient{a, b, c, d} {
		require.Equal(t, `["b","c",7]`, prArr(reader), reader.id.String())
		require.Equal(t, prArr(reader), reader.doc.RootObject().Get("arr").Marshal())
	}
}
