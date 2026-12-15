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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// slotDump lists every slot of arr in order with what collection and later
// inserts read from it: its identity, its element's and both removals.
func slotDump(arr *crdt.Array) []string {
	key := func(ticket *time.Ticket) string {
		if ticket == nil {
			return "-"
		}
		return ticket.Key()
	}
	var dump []string
	for _, n := range arr.AllRGANodes() {
		line := fmt.Sprintf("slot=%s removed=%s", key(n.PositionCreatedAt()), key(n.RemovedAt()))
		if elem := n.Element(); elem != nil {
			line += fmt.Sprintf(" elem=%s=%s movedAt=%s removedAt=%s",
				key(elem.CreatedAt()), elem.Marshal(), key(elem.MovedAt()), key(elem.RemovedAt()))
		}
		dump = append(dump, line)
	}
	return dump
}

// requireSameState checks that two replicas hold the same document, down to
// the slots and the size accounting.
func requireSameState(t *testing.T, want, got *document.Document) {
	t.Helper()
	require.Equal(t, want.Marshal(), got.Marshal())
	require.Equal(t,
		slotDump(want.RootObject().Get("arr").(*crdt.Array)),
		slotDump(got.RootObject().Get("arr").(*crdt.Array)))
	require.Equal(t, want.GarbageLen(), got.GarbageLen())
	require.Equal(t, want.DocSize(), got.DocSize())
	// The clone runs each operation apart from the root.
	for _, doc := range []*document.Document{want, got} {
		require.Equal(t, doc.RootObject().Get("arr").Marshal(), doc.Root().GetArray("arr").Marshal())
	}
}

func historyAnchorUpdate(t *testing.T, d *document.Document, fn func(arr *json.Array)) {
	t.Helper()
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		fn(r.GetArray("arr"))
		return nil
	}))
}

// TestHistoryReplayResolvesCollectedAnchor pins that an undo whose anchor a
// local collection purged lands where the anchor stood. The anchor here is a
// move slot, which is not an element identity, so insertAfter has no fallback
// for it and the undo used to fail with "child not found".
func TestHistoryReplayResolvesCollectedAnchor(t *testing.T) {
	d := document.New("history-anchor-collected")
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewArray("arr").AddString("x", "a", "b")
		return nil
	}))
	// Leave a and b on move slots: [x, a, b] with a's slot a move ticket.
	historyAnchorUpdate(t, d, func(arr *json.Array) { arr.MoveAfterByIndex(2, 1) })
	historyAnchorUpdate(t, d, func(arr *json.Array) { arr.MoveAfterByIndex(2, 1) })
	require.Equal(t, `{"arr":["x","a","b"]}`, d.Marshal())
	require.NoError(t, d.ClearHistory())

	// The undo of this removal anchors on a's slot.
	historyAnchorUpdate(t, d, func(arr *json.Array) { arr.Delete(2) })
	// Moving a leaves that slot dead, and the collection purges it.
	historyAnchorUpdate(t, d, func(arr *json.Array) { arr.MoveFront(arr.Get(1).CreatedAt()) })
	require.Equal(t, `{"arr":["a","x"]}`, d.Marshal())
	assert.Positive(t, d.GarbageCollect(d.VersionVector()))

	require.NoError(t, d.Undo())
	assert.Equal(t, `{"arr":["x","a"]}`, d.Marshal())
	require.NoError(t, d.Undo())
	assert.Equal(t, `{"arr":["x","a","b"]}`, d.Marshal())
	require.NoError(t, d.Redo())
	assert.Equal(t, `{"arr":["x","a"]}`, d.Marshal())
}

// TestHistoryReplayRewriteKeepsOrder pins that an undo replay which stops
// naming a dead anchor restores the same state as one that names it. Two
// stacked entries anchor on the same slot, which dies before they replay.
// Building a change pack makes the removal one a peer may collect, so the
// replay must resolve the anchor; without that the replay names the slot as
// it always did. The two documents must agree at every step, and the
// resolving one must not name the dead slot.
func TestHistoryReplayRewriteKeepsOrder(t *testing.T) {
	run := func(t *testing.T, sent bool) ([]string, []*time.Ticket, *time.Ticket) {
		d := document.New("history-anchor-order")
		require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewArray("arr").AddString("a", "b", "c")
			return nil
		}))
		require.NoError(t, d.ClearHistory())
		var dead *time.Ticket
		historyAnchorUpdate(t, d, func(arr *json.Array) {
			dead = arr.Get(0).CreatedAt()
			arr.MoveLast(arr.Get(1).CreatedAt())
		})
		historyAnchorUpdate(t, d, func(arr *json.Array) { arr.MoveLast(arr.Get(1).CreatedAt()) })
		historyAnchorUpdate(t, d, func(arr *json.Array) { arr.MoveLast(arr.Get(0).CreatedAt()) })
		before := 0
		if sent {
			before = len(d.CreateChangePack().Changes)
		}

		states := []string{d.Marshal()}
		for _, undo := range []bool{true, true, true, false, false, false} {
			if undo {
				require.NoError(t, d.Undo())
			} else {
				require.NoError(t, d.Redo())
			}
			states = append(states, d.Marshal())
		}

		if !sent {
			return states, nil, dead
		}
		var anchors []*time.Ticket
		for _, c := range d.CreateChangePack().Changes[before:] {
			for _, op := range c.Operations() {
				if mv, ok := op.(*operations.Move); ok {
					anchors = append(anchors, mv.PrevCreatedAt())
				}
			}
		}
		return states, anchors, dead
	}

	want, _, _ := run(t, false)
	got, anchors, dead := run(t, true)
	assert.Equal(t, want, got)
	assert.Equal(t, `{"arr":["a","b","c"]}`, got[3])
	for _, anchor := range anchors {
		assert.NotEqual(t, dead.Key(), anchor.Key())
	}
}

// TestHistoryReplaySkipsMemberOfRemovedArray: undoing the removal of an inner
// array restores a copy whose members share the identities of the original's.
// Another replica's undo of an insert into the original must not be sent: it
// names the removed original, which a peer may have collected, although the
// root finds the member by its identity alive in the copy.
func TestHistoryReplaySkipsMemberOfRemovedArray(t *testing.T) {
	srv, a, b, c := prTrio(t, func(r *json.Object) {
		arr := r.SetNewArray("arr")
		arr.AddNewArray().AddString("x")
		arr.AddString("k")
	})
	prUpdate(t, a, func(arr *json.Array) { arr.GetArray(0).AddString("z") })
	prSync(t, srv, true, a, b, c)
	prUpdate(t, b, func(arr *json.Array) { arr.Delete(0) })
	prSync(t, srv, true, b)
	require.NoError(t, b.doc.Undo())
	prUpdate(t, b, func(arr *json.Array) { arr.MoveAfterByIndex(1, 0) })
	prSync(t, srv, true, b)
	// a and c pull all of it. a reports them without having collected yet; c has.
	prSync(t, srv, true, a, c, b, a, c)
	require.Zero(t, c.doc.GarbageLen(), "c must have collected the original")
	require.Positive(t, a.doc.GarbageLen(), "a must hold the original uncollected")

	require.NoError(t, a.doc.Undo())
	require.Empty(t, prPendingOps(a))
	prDeliver(t, srv, a, b, c)
	require.Equal(t, `["k",["x","z"]]`, prArr(c))
}

// TestHistoryReplayRestoresRemovedValueAlive: a set an undo replays may
// replace an element a peer removed concurrently, and its redo restores that
// element. The copy must not bring the removal back on this replica alone: the
// wire does not carry it, so every other replica holds the value alive.
func TestHistoryReplayRestoresRemovedValueAlive(t *testing.T) {
	srv, a, b, c := prTrio(t, prABC)
	prUpdate(t, a, func(arr *json.Array) { arr.SetString(1, "x") })
	prSync(t, srv, false, a, b, c)
	prUpdate(t, b, func(arr *json.Array) { arr.Delete(1) })
	prSync(t, srv, false, b, a)
	require.Equal(t, `["a","c"]`, prArr(a))

	require.NoError(t, a.doc.Undo())
	require.NoError(t, a.doc.Redo())
	prSync(t, srv, false, a, b, c, a, b, c)
	require.Equal(t, `["a","x","c"]`, prArr(c))
	requireSameState(t, c.doc, a.doc)
	requireSameState(t, c.doc, b.doc)
}
