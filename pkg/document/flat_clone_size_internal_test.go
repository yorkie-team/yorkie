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

package document

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// TestFlatTreeCloneSize checks that a FlatTree change books the same size on
// the clone as on the root: a local edit or style books its whole change
// at once, as Tree does, so nothing waits on the clone for a later
// operation that an undo or a remote change could drop.
func TestFlatTreeCloneSize(t *testing.T) {
	newDoc := func(actor string) *Document {
		d := New("flat-clone-size")
		id, err := time.ActorIDFromHex(actor)
		require.NoError(t, err)
		d.SetActor(id)
		return d
	}
	d1, d2 := newDoc("000000000000000000000001"), newDoc("000000000000000000000002")
	same := func(d *Document, step string) {
		t.Helper()
		require.NoError(t, d.ensureClone())
		require.Equal(t, d.DocSize(), d.cloneRoot.DocSize(), step)
	}
	sync := func(from, to *Document) {
		t.Helper()
		pack := from.CreateChangePack()
		require.NoError(t, to.ApplyChangePack(change.NewPack(
			pack.DocumentKey, change.NewCheckpoint(0, 0), pack.Changes, time.InitialVersionVector, nil,
		)))
		require.NoError(t, from.ApplyChangePack(change.NewPack(
			pack.DocumentKey, pack.Checkpoint, nil, time.InitialVersionVector, nil,
		)))
	}
	up := func(d *Document, f func(*json.FlatTree)) {
		t.Helper()
		require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
			f(r.GetFlatTree("t"))
			return nil
		}))
	}
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("t", json.TreeNode{Type: "root", Children: []json.TreeNode{
			{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "abc"}}},
			{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "def"}}},
		}})
		return nil
	}))
	sync(d1, d2)
	same(d1, "create")

	up(d1, func(f *json.FlatTree) { f.Edit(2, 2, &json.TreeNode{Type: "text", Value: "x"}, 0) })
	same(d1, "edit")
	up(d1, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"k": "v"}) })
	same(d1, "style")
	up(d1, func(f *json.FlatTree) { f.Edit(5, 5, nil, 1) })
	same(d1, "split")
	up(d1, func(f *json.FlatTree) { f.RemoveStyle(0, 1, []string{"k"}) })
	same(d1, "remove style")
	up(d1, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"k": "w"}) })
	same(d1, "style again")

	// d2 styles and edits concurrently; d1 takes them on its clone as well
	up(d2, func(f *json.FlatTree) { f.Style(5, 6, map[string]string{"q": "1"}) })
	up(d2, func(f *json.FlatTree) { f.Edit(6, 7, nil, 0) })
	sync(d2, d1)
	same(d1, "remote")

	require.NoError(t, d1.Undo())
	same(d1, "undo style")
	require.NoError(t, d1.Undo())
	same(d1, "undo remove style")
	require.NoError(t, d1.Redo())
	same(d1, "redo")
	up(d1, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"z": "1"}) })
	require.NoError(t, d1.Undo())
	same(d1, "style then undo")

	sync(d1, d2)
	sync(d2, d1)
	vector := time.NewVersionVector()
	vector.Set(d1.ActorID(), time.MaxLamport)
	vector.Set(d2.ActorID(), time.MaxLamport)
	require.Positive(t, d1.GarbageCollect(vector))
	same(d1, "gc")
	up(d1, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"k": "after gc"}) })
	same(d1, "style after gc")
	same(d2, "the other replica")
}
