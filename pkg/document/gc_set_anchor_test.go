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

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// These tests pin the set anchor for K2: an ArraySet resolves through the slot
// its producer saw the element in, recovered from the change's version vector,
// instead of the element's first slot. Once the element moved, the first slot
// is one the producer has seen dead, and a peer may already have collected it.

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

// TestSetAnchorSurvivesSnapshotAndDeepCopy: a replica rebuilt from a snapshot
// or a deep copy picks the same anchor as the original for every vector, so it
// resolves an in-flight set the same way.
func TestSetAnchorSurvivesSnapshotAndDeepCopy(t *testing.T) {
	srv, a, b, _ := prTrio(t, prABC)
	prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
	prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(0, 2) })
	prUpdate(t, b, func(arr *json.Array) { arr.MoveAfterByIndex(1, 0) })
	prSync(t, srv, false, a, b, a)
	require.Equal(t, prArr(a), prArr(b))

	full := a.doc.VersionVector()
	var vectors []time.VersionVector
	for _, actor := range []time.ActorID{a.id, b.id} {
		for lamport := int64(0); lamport <= full.MaxLamport(); lamport++ {
			vector := full.DeepCopy()
			vector.Set(actor, lamport)
			vectors = append(vectors, vector)
		}
	}
	requireSetAnchorParity(t, a, vectors)
}

// TestSetAnchorSurvivesSnapshotAfterCollection: the same parity once
// collection purged some of the moved element's slots, so a snapshot carries a
// removedAt chain that reaches a purged slot. It checks every vector that a
// set still in flight can carry: one at or after minVV on every actor.
func TestSetAnchorSurvivesSnapshotAfterCollection(t *testing.T) {
	run := func(gc bool) (*advServer, *advClient, *advClient, *advClient) {
		srv, a, b, c := prTrio(t, prABC)
		// Moves everyone has seen: their slots are collectable.
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(0, 2) })
		prSync(t, srv, gc, a, b, c, a, b, c)
		// Moves c has not seen: their slots stay.
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
		prUpdate(t, b, func(arr *json.Array) { arr.MoveAfterByIndex(1, 0) })
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(0, 1) })
		prSync(t, srv, gc, a, b, a)
		require.Equal(t, prArr(a), prArr(b))
		return srv, a, b, c
	}
	_, offA, _, _ := run(false)
	srv, a, b, c := run(true)
	require.Positive(t, a.doc.GarbageLen(), "a must still hold the slots c has not seen")
	require.Less(t, a.doc.GarbageLen(), offA.doc.GarbageLen(), "a must have collected the slots everyone saw")

	minVV := srv.minVV()
	full := a.doc.VersionVector()
	vectors := []time.VersionVector{full.DeepCopy()}
	for _, actor := range []time.ActorID{a.id, b.id, c.id} {
		var next []time.VersionVector
		for _, vector := range vectors {
			for lamport := minVV.VersionOf(actor); lamport <= full.VersionOf(actor); lamport++ {
				v := vector.DeepCopy()
				v.Set(actor, lamport)
				next = append(next, v)
			}
		}
		vectors = next
	}
	require.Greater(t, len(vectors), 1)
	requireSetAnchorParity(t, a, vectors)
}

// requireSetAnchorParity checks that a replica rebuilt from the client's
// snapshot, and a deep copy of its array, pick the client's set anchor for
// every element under every given vector.
func requireSetAnchorParity(t *testing.T, c *advClient, vectors []time.VersionVector) {
	t.Helper()
	orig := c.doc.RootObject().Get("arr").(*crdt.Array)
	bytes, err := converter.ObjectToBytes(c.doc.RootObject())
	require.NoError(t, err)
	restoredRoot, err := converter.BytesToObject(bytes)
	require.NoError(t, err)
	restored := restoredRoot.Get("arr").(*crdt.Array)
	copied, err := orig.DeepCopy()
	require.NoError(t, err)

	for _, elem := range orig.Elements() {
		for _, vector := range vectors {
			want := orig.SetAnchor(elem.CreatedAt(), vector, nil).Key()
			require.Equal(t, want, restored.SetAnchor(elem.CreatedAt(), vector, nil).Key(), "snapshot")
			require.Equal(t, want, copied.(*crdt.Array).SetAnchor(elem.CreatedAt(), vector, nil).Key(), "deep copy")
		}
	}
}
