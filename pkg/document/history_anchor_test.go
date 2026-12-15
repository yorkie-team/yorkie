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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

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
