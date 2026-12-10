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

// These tests pin the producer rule of docs/design/garbage-collection.md:
// once a replica has seen a node dead, it never names that node in an
// operation it produces, history included. Each one builds the window in
// which a peer has already collected a node while the producer has seen its
// removal but not collected it yet (yorkie#2443), and then has the producer
// emit the operation that used to name the node.

package document_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

func prUpdate(t *testing.T, c *advClient, fn func(arr *json.Array)) {
	t.Helper()
	require.NoError(t, c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		fn(r.GetArray("arr"))
		return nil
	}))
}

func prSync(t *testing.T, srv *advServer, gc bool, cs ...*advClient) {
	t.Helper()
	for _, c := range cs {
		require.NoError(t, srv.sync(c, gc), "sync %s", c.id.String()[22:])
	}
}

func prArr(c *advClient) string {
	return c.doc.Root().GetArray("arr").Marshal()
}

// prTrio returns three clients that all hold arr = init.
func prTrio(t *testing.T, init func(r *json.Object)) (*advServer, *advClient, *advClient, *advClient) {
	t.Helper()
	srv := newAdvServer()
	cs := newAdvClients(t, 3)
	require.NoError(t, cs[0].doc.Update(func(r *json.Object, _ *presence.Presence) error {
		init(r)
		return nil
	}))
	for range 2 {
		prSync(t, srv, true, cs...)
	}
	return srv, cs[0], cs[1], cs[2]
}

func prABC(r *json.Object) { r.SetNewArray("arr").AddString("a", "b", "c") }

// prWindow is run after the removal reached the server: c collects it while a
// has applied it but has not collected it yet.
func prWindow(t *testing.T, srv *advServer, a, c *advClient) {
	t.Helper()
	prSync(t, srv, true, a, c, a, c)
	require.Equal(t, 0, c.doc.GarbageLen(), "c must have collected the removal")
	require.Positive(t, a.doc.GarbageLen(), "a must hold the removal uncollected")
}

// prDeliver pushes a's change and has b and c apply it, then checks that all
// three converge.
func prDeliver(t *testing.T, srv *advServer, a, b, c *advClient) {
	t.Helper()
	prSync(t, srv, true, a, b, c, a, b, c)
	require.Equal(t, prArr(a), prArr(b))
	require.Equal(t, prArr(a), prArr(c))
}

func prPendingOps(c *advClient) []operations.Operation {
	var ops []operations.Operation
	for _, ch := range c.doc.CreateChangePack().Changes {
		ops = append(ops, ch.Operations()...)
	}
	return ops
}

// deadSlots maps each dead position slot of arr to its removedAt.
func deadSlots(arr *crdt.Array) map[string]string {
	slots := map[string]string{}
	for _, n := range arr.AllRGANodes() {
		if n.Element() == nil {
			slots[n.PositionCreatedAt().Key()] = n.RemovedAt().Key()
		}
	}
	return slots
}

func TestProducerRuleAppendAnchor(t *testing.T) {
	t.Run("append after a seen tail removal", func(t *testing.T) {
		srv, a, b, c := prTrio(t, prABC)
		prUpdate(t, b, func(arr *json.Array) { arr.Delete(2) })
		prSync(t, srv, true, b)
		prWindow(t, srv, a, c)

		prUpdate(t, a, func(arr *json.Array) { arr.AddString("d") })
		prDeliver(t, srv, a, b, c)
		require.Equal(t, `["a","b","d"]`, prArr(c))
	})

	t.Run("MoveLast after a seen tail removal", func(t *testing.T) {
		srv, a, b, c := prTrio(t, prABC)
		prUpdate(t, b, func(arr *json.Array) { arr.Delete(2) })
		prSync(t, srv, true, b)
		prWindow(t, srv, a, c)

		prUpdate(t, a, func(arr *json.Array) { arr.MoveLast(arr.Get(0).CreatedAt()) })
		prDeliver(t, srv, a, b, c)
		require.Equal(t, `["b","a"]`, prArr(c))
	})
}

func TestProducerRuleSetOnMovedElement(t *testing.T) {
	t.Run("set on an unmoved element stays ArraySet", func(t *testing.T) {
		_, a, _, _ := prTrio(t, prABC)
		prUpdate(t, a, func(arr *json.Array) { arr.SetString(1, "B") })
		ops := prPendingOps(a)
		require.Len(t, ops, 1)
		require.IsType(t, &operations.ArraySet{}, ops[0])
	})

	t.Run("set on a moved element replaces at the current slot", func(t *testing.T) {
		srv, a, b, c := prTrio(t, prABC)
		// "a" moves after "c": its first slot is now dead.
		prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
		prSync(t, srv, true, a, b, c, b, c)
		require.Equal(t, 0, c.doc.GarbageLen(), "c must have collected the first slot")
		require.Positive(t, a.doc.GarbageLen(), "a must hold the first slot uncollected")

		prUpdate(t, a, func(arr *json.Array) { arr.SetInteger(2, 7) })
		ops := prPendingOps(a)
		require.Len(t, ops, 2)
		require.IsType(t, &operations.Add{}, ops[0])
		require.IsType(t, &operations.Remove{}, ops[1])
		prDeliver(t, srv, a, b, c)
		require.Equal(t, `["b","c",7]`, prArr(c))

		// Undo restores the replaced value at the same place, redo sets it
		// again, and both converge.
		require.NoError(t, a.doc.Undo())
		prDeliver(t, srv, a, b, c)
		require.Equal(t, `["b","c","a"]`, prArr(c))
		require.NoError(t, a.doc.Redo())
		prDeliver(t, srv, a, b, c)
		require.Equal(t, `["b","c",7]`, prArr(c))
	})
}

func TestProducerRuleLWWLoserSlot(t *testing.T) {
	srv, a, b, _ := prTrio(t, prABC)
	// Concurrent moves of "a". Whichever loses leaves a dead slot whose
	// removedAt must be the winning move on both replicas, and in a snapshot.
	prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
	prUpdate(t, b, func(arr *json.Array) { arr.MoveAfterByIndex(1, 0) })
	prSync(t, srv, false, a, b, a)
	require.Equal(t, prArr(a), prArr(b))

	arrA := a.doc.RootObject().Get("arr").(*crdt.Array)
	arrB := b.doc.RootObject().Get("arr").(*crdt.Array)
	slotsA, slotsB := deadSlots(arrA), deadSlots(arrB)
	require.Len(t, slotsA, 2, "first slot and the loser slot")

	// A snapshot keeps each dead slot's removedAt.
	for _, c := range []*advClient{a, b} {
		bytes, err := converter.ObjectToBytes(c.doc.RootObject())
		require.NoError(t, err)
		obj, err := converter.BytesToObject(bytes)
		require.NoError(t, err)
		require.Equal(t, deadSlots(c.doc.RootObject().Get("arr").(*crdt.Array)), deadSlots(obj.Get("arr").(*crdt.Array)))
	}

	// The first slot dies with whichever move a replica applies first, so
	// its removedAt differs and either is sound. The loser slot must carry
	// the winner on both.
	for _, elem := range arrA.Elements() {
		delete(slotsA, elem.CreatedAt().Key())
		delete(slotsB, elem.CreatedAt().Key())
	}
	require.Len(t, slotsA, 1)
	require.Equal(t, slotsA, slotsB)
}

func TestProducerRuleByIDTargets(t *testing.T) {
	for name, move := range map[string]func(arr *json.Array, target *time.Ticket){
		"MoveLast":   func(arr *json.Array, target *time.Ticket) { arr.MoveLast(target) },
		"MoveFront":  func(arr *json.Array, target *time.Ticket) { arr.MoveFront(target) },
		"MoveBefore": func(arr *json.Array, target *time.Ticket) { arr.MoveBefore(arr.Get(0).CreatedAt(), target) },
	} {
		t.Run(name+" of a seen-removed target is a no-op", func(t *testing.T) {
			srv, a, b, c := prTrio(t, prABC)
			var stale *time.Ticket
			prUpdate(t, a, func(arr *json.Array) { stale = arr.Get(1).CreatedAt() })
			prUpdate(t, b, func(arr *json.Array) { arr.Delete(1) })
			prSync(t, srv, true, b)
			prWindow(t, srv, a, c)

			prUpdate(t, a, func(arr *json.Array) { move(arr, stale) })
			require.Empty(t, prPendingOps(a))
			prDeliver(t, srv, a, b, c)
			require.Equal(t, `["a","c"]`, prArr(c))
		})
	}
}

func TestProducerRuleHistory(t *testing.T) {
	t.Run("undo anchor survives local collection", func(t *testing.T) {
		srv, a, b, c := prTrio(t, prABC)
		// a's undo entry re-adds "b" after "a"; b then removes "a", and a
		// collects both before it undoes.
		prUpdate(t, a, func(arr *json.Array) { arr.Delete(1) })
		prUpdate(t, b, func(arr *json.Array) { arr.Delete(0) })
		prSync(t, srv, true, a, b, c, a, b, c, a)
		require.Equal(t, 0, a.doc.GarbageLen())

		require.NoError(t, a.doc.Undo())
		prDeliver(t, srv, a, b, c)
		require.Equal(t, `["b","c"]`, prArr(c))
	})

	t.Run("undo of a multi-element removal keeps order", func(t *testing.T) {
		srv, a, b, c := prTrio(t, prABC)
		// One change removes "b" and "c"; its undo re-adds "c" after the
		// copy of "b" it re-adds first, not after b's tombstone.
		prUpdate(t, a, func(arr *json.Array) {
			arr.Delete(1)
			arr.Delete(1)
		})
		prSync(t, srv, true, a, b, c)
		require.NoError(t, a.doc.Undo())
		require.Equal(t, `["a","b","c"]`, prArr(a))
		prDeliver(t, srv, a, b, c)
	})

	t.Run("undo in a collected array is dropped", func(t *testing.T) {
		srv, a, b, c := prTrio(t, func(r *json.Object) { r.SetNewArray("arr").AddNewArray() })
		prUpdate(t, a, func(arr *json.Array) { arr.GetArray(0).AddString("y") })
		prSync(t, srv, true, a, b, c)
		prUpdate(t, b, func(arr *json.Array) { arr.Delete(0) })
		prSync(t, srv, true, b, a, c, a, b, c, a)
		require.Equal(t, 0, a.doc.GarbageLen())

		require.NoError(t, a.doc.Undo())
		require.Empty(t, prPendingOps(a))
		prDeliver(t, srv, a, b, c)
		require.Equal(t, `[]`, prArr(c))
	})

	t.Run("undo under a seen-removed ancestor is dropped", func(t *testing.T) {
		srv, a, b, c := prTrio(t, func(r *json.Object) { r.SetNewArray("arr").AddNewArray().AddString("y") })
		prUpdate(t, a, func(arr *json.Array) { arr.GetArray(0).Delete(0) })
		prSync(t, srv, false, a, b, c)
		prUpdate(t, b, func(arr *json.Array) { arr.Delete(0) })
		prSync(t, srv, false, b, a)

		// The inner array is only removed with its parent: a remote that
		// collected the parent cannot resolve an op on it.
		require.NoError(t, a.doc.Undo())
		require.Empty(t, prPendingOps(a))
		prDeliver(t, srv, a, b, c)
	})
}

// TestProducerRuleAppendOrder pins the order change accepted as K1. An append
// made after a seen tail removal anchors on the last live slot, so it lands
// before a concurrent, older insert at that slot. Without the rule it anchors
// on the tombstone and lands after it: ["a","b","y","e"].
func TestProducerRuleAppendOrder(t *testing.T) {
	srv, a, b, c := prTrio(t, prABC)
	prUpdate(t, b, func(arr *json.Array) { arr.Delete(2) })
	prSync(t, srv, true, b)
	prUpdate(t, c, func(arr *json.Array) { arr.InsertStringAfter(1, "y") })
	prSync(t, srv, true, a)

	prUpdate(t, a, func(arr *json.Array) { arr.AddString("e") })
	prDeliver(t, srv, a, b, c)
	require.Equal(t, `["a","b","e","y"]`, prArr(c))
}
