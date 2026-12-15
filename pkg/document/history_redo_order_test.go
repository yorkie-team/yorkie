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

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// TestRedoAfterPeerRemovedAnchorOrder: A inserts v5 then v0 after D,
// undoes both, and B removes D. Once A has reported D's removal, A redoes
// both. The plain-list result is [a, v0, v5] (main gives it too: both land
// right behind the dead D, newest first). Re-anchoring each redo on the
// nearest live slot without remembering the first placement puts v0 behind
// v5. No collection is needed; only the reported removal.
func TestRedoAfterPeerRemovedAnchorOrder(t *testing.T) {
	for _, gc := range []bool{false, true} {
		srv := newAdvServer()
		cs := newAdvClients(t, 3)
		a, b, c := cs[0], cs[1], cs[2]
		require.NoError(t, seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("a", "D") }))
		require.NoError(t, srv.syncAll(2, gc, a, b, c))
		require.NoError(t, seenUpdate(a, func(r *json.Object) { r.GetArray("arr").InsertIntegerAfter(1, 5) }))
		require.NoError(t, seenUpdate(a, func(r *json.Object) { r.GetArray("arr").InsertIntegerAfter(1, 0) }))
		require.Equal(t, `{"arr":["a","D",0,5]}`, a.doc.Marshal())
		require.NoError(t, a.doc.Undo())
		require.NoError(t, a.doc.Undo())
		require.Equal(t, `{"arr":["a","D"]}`, a.doc.Marshal())
		require.NoError(t, seenUpdate(b, func(r *json.Object) { r.GetArray("arr").Delete(1) }))
		require.NoError(t, srv.syncAll(3, gc, b, a, c))
		require.NoError(t, a.doc.Redo())
		require.NoError(t, a.doc.Redo())
		require.NoError(t, srv.syncAll(3, gc, a, b, c))
		require.Equal(t, `{"arr":["a",0,5]}`, a.doc.Marshal(), "gc=%v", gc)
		require.NoError(t, seenConverged(a, b, c), "gc=%v", gc)
	}
}

// TestUndoFrontRemovalsAfterLocalCollection removes the first element
// four times, collects locally, and undoes all four. Each reverse anchors on
// the element removed just before it, and every one of those was purged.
func TestUndoFrontRemovalsAfterLocalCollection(t *testing.T) {
	d := document.New("front-removals")
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewArray("arr").AddString("x1", "p", "x2", "q", "s")
		return nil
	}))
	for range 4 {
		require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
			r.GetArray("arr").Delete(0)
			return nil
		}))
	}
	require.Equal(t, `{"arr":["s"]}`, d.Marshal())
	require.Positive(t, d.GarbageCollect(d.VersionVector()))
	for i := range 4 {
		require.NoError(t, d.Undo(), "undo %d", i)
	}
	require.Equal(t, `{"arr":["x1","p","x2","q","s"]}`, d.Marshal())
}
