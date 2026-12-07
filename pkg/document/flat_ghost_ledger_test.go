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

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/test/helper"
)

// broadcast sends the local changes of from to every other document through
// the wire encoding, then acknowledges them on from.
func broadcast(t *testing.T, from *document.Document, tos ...*document.Document) {
	t.Helper()
	pack := from.CreateChangePack()
	pbPack, err := converter.ToChangePack(pack)
	require.NoError(t, err)
	for _, to := range tos {
		decoded, err := converter.FromChangePack(pbPack)
		require.NoError(t, err)
		require.NoError(t, to.ApplyChangePack(change.NewPack(
			pack.DocumentKey, change.NewCheckpoint(0, 0), decoded.Changes, time.InitialVersionVector, nil,
		)))
	}
	require.NoError(t, from.ApplyChangePack(change.NewPack(
		pack.DocumentKey, pack.Checkpoint, nil, time.InitialVersionVector, nil,
	)))
}

func flatSnapshot(t *testing.T, d *document.Document) []byte {
	t.Helper()
	b, err := converter.SnapshotToBytes(d.RootObject(), nil)
	require.NoError(t, err)
	return b
}

// flatTreeOf returns the FlatTree at key "f" of the document.
func flatTreeOf(d *document.Document) *crdt.FlatTree {
	return d.RootObject().Get("f").(*crdt.FlatTree)
}

// TestFlatTreeGhostJoinLedger pins what joining two ghosts removed by one
// actor at different tickets does: the joined ghost keeps the later
// ticket, so a replica that purged both and one that purged only the first
// (or loaded a snapshot taken between) record a different ticket for the
// first piece, and an undo of the first deletion cancels a different
// ticket on each. Both tickets were known everywhere before either purge,
// so no change can tell them apart: every view, size and later edit is the
// same, and once the cancels are known everywhere the ledgers are pruned
// and the snapshots are equal too.
func TestFlatTreeGhostJoinLedger(t *testing.T) {
	actorA, _ := time.ActorIDFromHex("000000000000000000000001")
	actorB, _ := time.ActorIDFromHex("000000000000000000000002")
	actorC, _ := time.ActorIDFromHex("000000000000000000000003")
	key := helper.TestKey(t)
	d1, d2 := document.New(key), document.New(key)
	d1.SetActor(actorA)
	d2.SetActor(actorB)
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("f", flatParas("abcd"))
		return nil
	}))
	broadcast(t, d1, d2)
	require.NoError(t, d1.ClearHistory())

	// one actor removes b, then c: two adjacent pieces of one insertion
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(2, 3, nil, 0)
		return nil
	}, "remove b"))
	broadcast(t, d1, d2)
	afterB := d1.VersionVector().DeepCopy()
	afterB.Set(actorB, time.MaxLamport)
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(2, 3, nil, 0)
		return nil
	}, "remove c"))
	broadcast(t, d1, d2)
	assert.Equal(t, "<root><p>ad</p></root>", flatXML(d1, "f"))

	// d1 purges both and joins them; d2 purges only b, and d3 loads d2's
	// snapshot taken then
	everything := helper.MaxVersionVector(actorA, actorB, actorC)
	assert.Equal(t, 2, d1.GarbageCollect(everything))
	assert.Equal(t, 1, d2.GarbageCollect(afterB))
	ghosts := func(d *document.Document) int {
		n := 0
		for _, node := range flatTreeOf(d).Nodes() {
			if node.Value().Ghost {
				n++
			}
		}
		return n
	}
	assert.Equal(t, 1, ghosts(d1), "the two ghosts are one")
	assert.Equal(t, 1, ghosts(d2))

	d3 := document.New(key)
	d3.SetActor(actorC)
	pack := change.NewPack(key, change.InitialCheckpoint, nil, d2.VersionVector().DeepCopy(), nil)
	pack.Snapshot = flatSnapshot(t, d2)
	require.NoError(t, d3.ApplyChangePack(pack))
	assert.Equal(t, 0, d2.GarbageCollect(afterB))
	assert.Equal(t, 1, d2.GarbageCollect(everything), "d2 purges c later")
	assert.Equal(t, 1, ghosts(d2), "and joins it")
	assert.Equal(t, 1, ghosts(d3))

	// undo the removal of c, then of b: the second cancels the later
	// ticket on d1 and on d2, the earlier one on d3
	require.NoError(t, d1.Undo())
	broadcast(t, d1, d2, d3)
	require.NoError(t, d1.Undo())
	broadcast(t, d1, d2, d3)
	for _, d := range []*document.Document{d1, d2, d3} {
		assert.Equal(t, "<root><p>abcd</p></root>", flatXML(d, "f"))
	}
	assert.Equal(t, d1.DocSize(), d2.DocSize())
	assert.Equal(t, d1.DocSize(), d3.DocSize())
	assert.Equal(t, flatSnapshot(t, d1), flatSnapshot(t, d2))
	assert.NotEqual(t, flatSnapshot(t, d1), flatSnapshot(t, d3), "the ledgers name different tickets")

	// concurrent edits on every replica, none of which knows the others'
	require.NoError(t, d2.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(3, 3, &json.TreeNode{Type: "text", Value: "X"}, 0)
		return nil
	}))
	require.NoError(t, d3.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(2, 4, nil, 0)
		return nil
	}))
	require.NoError(t, d1.Redo())
	broadcast(t, d2, d1, d3)
	broadcast(t, d3, d1, d2)
	broadcast(t, d1, d2, d3)
	want := flatXML(d1, "f")
	for _, d := range []*document.Document{d2, d3} {
		assert.Equal(t, want, flatXML(d, "f"))
	}
	assert.Equal(t, d1.DocSize(), d2.DocSize())
	assert.Equal(t, d1.DocSize(), d3.DocSize())

	// once everything is known everywhere: same GC, same ledgers
	n1, n2, n3 := d1.GarbageCollect(everything), d2.GarbageCollect(everything), d3.GarbageCollect(everything)
	assert.Equal(t, n1, n2)
	assert.Equal(t, n1, n3)
	assert.Equal(t, d1.DocSize(), d2.DocSize())
	assert.Equal(t, d1.DocSize(), d3.DocSize())
	assert.Equal(t, flatSnapshot(t, d1), flatSnapshot(t, d2))
	assert.Equal(t, flatSnapshot(t, d1), flatSnapshot(t, d3))

	require.NoError(t, d3.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(1, 1, &json.TreeNode{Type: "text", Value: "Y"}, 0)
		return nil
	}))
	require.NoError(t, d1.Undo())
	broadcast(t, d3, d1, d2)
	broadcast(t, d1, d2, d3)
	want = flatXML(d1, "f")
	for _, d := range []*document.Document{d2, d3} {
		assert.Equal(t, want, flatXML(d, "f"))
	}
	t.Log(want)
}
