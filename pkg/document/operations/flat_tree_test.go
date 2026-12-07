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

package operations_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// newFlatTreeTestRoot builds a root holding a FlatTree under key "t" with
// <root><p>abc</p><p>def</p></root>: tokens p, text, a, b, c, p, text, d,
// e, f as one insertion.
func newFlatTreeTestRoot(t *testing.T, actor time.ActorID) (*crdt.Root, *crdt.FlatTree) {
	t.Helper()
	var tokens []crdt.FlatToken
	for _, s := range []string{"abc", "def"} {
		tokens = append(tokens,
			crdt.FlatToken{Marker: crdt.NewFlatMarker("p", crdt.IntLevel(1))},
			crdt.FlatToken{Marker: crdt.NewFlatMarker(crdt.FlatTextType, crdt.IntLevel(2))},
		)
		for _, r := range s {
			tokens = append(tokens, crdt.FlatToken{Char: r})
		}
	}
	tree := crdt.NewFlatTree(time.NewTicket(1, 1, actor), tokens, "root")
	obj := crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket)
	obj.Set("t", tree)
	root := crdt.NewRoot(obj)
	require.Equal(t, "<root><p>abc</p><p>def</p></root>", tree.ToXML())
	return root, tree
}

// assertRebuiltSize checks that root's document size is the one a root
// rebuilt from a copy of its content computes.
func assertRebuiltSize(t *testing.T, root *crdt.Root) {
	t.Helper()
	copied, err := root.Object().DeepCopy()
	require.NoError(t, err)
	assert.Equal(t, crdt.NewRoot(copied.(*crdt.Object)).DocSize(), root.DocSize())
}

func TestFlatTreeEdit(t *testing.T) {
	actor, _ := time.ActorIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaa")
	tick := func(lamport int64) *time.Ticket { return time.NewTicket(lamport, 0, actor) }

	t.Run("an undo after GC revives the removed tokens in place", func(t *testing.T) {
		root, tree := newFlatTreeTestRoot(t, actor)
		head := crdt.NewRGATreeSplitNodeID(time.NewTicket(1, 1, actor), 0)

		// remove "bc"
		edit := operations.NewFlatTreeEdit(tree.CreatedAt(),
			crdt.NewRGATreeSplitNodePos(head, 3), crdt.NewRGATreeSplitNodePos(head, 5),
			nil, tick(2), nil, crdt.RestoreModeNone, nil)
		res, err := edit.Execute(root, operations.OpSourceLocal, nil)
		require.NoError(t, err)
		assert.True(t, res.Observable)
		assert.Equal(t, "<root><p>a</p><p>def</p></root>", tree.ToXML())
		reverse, ok := res.Reverse.(*operations.FlatTreeEdit)
		require.True(t, ok)
		assert.Equal(t, crdt.RestoreModeRestore, reverse.RestoreMode())

		// every replica knows the removal: GC strips it to a ghost
		vv := time.NewVersionVector()
		vv.Set(actor, 2)
		purged, err := root.GarbageCollect(vv)
		require.NoError(t, err)
		assert.Equal(t, 1, purged)
		assert.Equal(t, "bc", reverse.RestoreSpans()[0].Value.String())
		assertRebuiltSize(t, root)

		reverse.SetExecutedAt(tick(3))
		res, err = reverse.Execute(root, operations.OpSourceUndoRedo, nil)
		require.NoError(t, err)
		assert.True(t, res.Observable)
		assert.Equal(t, "<root><p>abc</p><p>def</p></root>", tree.ToXML())
		assertRebuiltSize(t, root)

		// and the redo removes it again
		redo, ok := res.Reverse.(*operations.FlatTreeEdit)
		require.True(t, ok)
		assert.Equal(t, crdt.RestoreModeRetombstone, redo.RestoreMode())
		redo.SetExecutedAt(tick(4))
		_, err = redo.Execute(root, operations.OpSourceUndoRedo, nil)
		require.NoError(t, err)
		assert.Equal(t, "<root><p>a</p><p>def</p></root>", tree.ToXML())
	})

	t.Run("a restore no honest undo sends is reported locally, skipped on replay", func(t *testing.T) {
		root, tree := newFlatTreeTestRoot(t, actor)
		head := crdt.NewRGATreeSplitNodeID(time.NewTicket(1, 1, actor), 0)
		edit := operations.NewFlatTreeEdit(tree.CreatedAt(),
			crdt.NewRGATreeSplitNodePos(head, 3), crdt.NewRGATreeSplitNodePos(head, 5),
			nil, tick(2), nil, crdt.RestoreModeNone, nil)
		res, err := edit.Execute(root, operations.OpSourceLocal, nil)
		require.NoError(t, err)
		reverse := res.Reverse.(*operations.FlatTreeEdit)
		reverse.RestoreSpans()[0].Value.Tokens[0] = crdt.FlatToken{Marker: crdt.NewFlatMarker("p", crdt.IntLevel(1))}
		reverse.SetExecutedAt(tick(3))
		before := root.DocSize()

		_, err = reverse.Execute(root, operations.OpSourceUndoRedo, nil)
		assert.ErrorIs(t, err, crdt.ErrInvalidRestoreValue)
		res, err = reverse.Execute(root, operations.OpSourceRemote, nil)
		require.NoError(t, err)
		assert.False(t, res.Observable)
		assert.Equal(t, "<root><p>a</p><p>def</p></root>", tree.ToXML())
		assert.Equal(t, before, root.DocSize())
	})

	t.Run("a restore identity the change cannot know is refused", func(t *testing.T) {
		root, tree := newFlatTreeTestRoot(t, actor)
		other, _ := time.ActorIDFromHex("bbbbbbbbbbbbbbbbbbbbbbbb")
		span := &crdt.FlatRestoreSpan{
			CreatedAt: time.NewTicket(9, 0, other), Start: 0, End: 1,
			Value: crdt.NewFlatTokens([]crdt.FlatToken{{Char: 'x'}}, nil),
		}
		edit := operations.NewFlatTreeEdit(tree.CreatedAt(), nil, nil, nil, tick(2),
			[]*crdt.FlatRestoreSpan{span}, crdt.RestoreModeRestore, nil)
		vv := time.NewVersionVector()
		vv.Set(actor, 2)
		_, err := edit.Execute(root, operations.OpSourceRemote, vv)
		assert.ErrorIs(t, err, operations.ErrUnknownRestoreIdentity)
	})
}

func TestFlatTreeStyle(t *testing.T) {
	actor, _ := time.ActorIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaa")
	tick := func(lamport int64) *time.Ticket { return time.NewTicket(lamport, 0, actor) }

	root, tree := newFlatTreeTestRoot(t, actor)
	created := time.NewTicket(1, 1, actor)
	marker := crdt.NewRGATreeSplitNodeID(created, 0)
	last := crdt.NewRGATreeSplitNodeID(created, 4)
	writes := []crdt.FlatAttrWrite{{Key: "k", Value: "v"}}

	style := operations.NewFlatTreeStyle(tree.CreatedAt(), marker, writes, last, tick(2))
	res, err := style.Execute(root, operations.OpSourceLocal, nil)
	require.NoError(t, err)
	assert.Equal(t, `<root><p k="v">abc</p><p>def</p></root>`, tree.ToXML())
	assert.Equal(t, 1, root.GarbageLen(), "the range write waits in GC")
	before := root.DocSize().Live

	// the range write is dropped once every replica knows it, and the
	// marker's size shrinks with it
	vv := time.NewVersionVector()
	vv.Set(actor, 2)
	_, err = root.GarbageCollect(vv)
	require.NoError(t, err)
	assert.Equal(t, 0, root.GarbageLen())
	assert.Empty(t, tree.FindMarker(marker).Pending)
	after := root.DocSize().Live
	assert.Less(t, after.Total(), before.Total())
	assertRebuiltSize(t, root)

	// the reverse writes back the previous value over the same range
	reverse, ok := res.Reverse.(*operations.FlatTreeStyle)
	require.True(t, ok)
	assert.Equal(t, last, reverse.Last())
	assert.True(t, reverse.HasUndo())
	reverse.SetExecutedAt(tick(3))
	_, err = reverse.Execute(root, operations.OpSourceUndoRedo, nil)
	require.NoError(t, err)
	assert.Equal(t, `<root><p>abc</p><p>def</p></root>`, tree.ToXML())
}

func TestFlatTreeStyleReversePerMarker(t *testing.T) {
	actor, _ := time.ActorIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaa")
	tick := func(lamport int64) *time.Ticket { return time.NewTicket(lamport, 0, actor) }
	created := time.NewTicket(1, 1, actor)
	first, second := crdt.NewRGATreeSplitNodeID(created, 0), crdt.NewRGATreeSplitNodeID(created, 5)
	last := crdt.NewRGATreeSplitNodeID(created, 9)

	// the second paragraph is a piece of the first, with a value of its own
	setup := func(t *testing.T) (*crdt.Root, *crdt.FlatTree) {
		root, tree := newFlatTreeTestRoot(t, actor)
		tree.FindMarker(first).Set("a", "1", false, tick(2))
		tree.FindMarker(second).Set("a", "2", false, tick(3))
		tree.FindMarker(second).SplitOf = first
		return root, tree
	}

	t.Run("each marker gets its own value back", func(t *testing.T) {
		root, tree := setup(t)
		style := operations.NewFlatTreeStyle(tree.CreatedAt(), first, []crdt.FlatAttrWrite{{Key: "a", Value: "3"}},
			last, tick(4))
		res, err := style.Execute(root, operations.OpSourceLocal, nil)
		require.NoError(t, err)
		assert.Equal(t, `<root><p a="3">abc</p><p a="3">def</p></root>`, tree.ToXML())
		reverse, ok := res.Reverse.(*operations.FlatTreeStyle)
		require.True(t, ok)
		reverses, err := reverse.ExpandUndo(root)
		require.NoError(t, err)
		require.Len(t, reverses, 2)
		// each a range up to the next piece, the last one up to the style's
		assert.True(t, reverses[0].Last().Equal(second))
		assert.True(t, reverses[1].Last().Equal(last))
		for i, r := range reverses {
			r.SetExecutedAt(tick(int64(5 + i)))
			_, err := r.Execute(root, operations.OpSourceUndoRedo, nil)
			require.NoError(t, err)
		}
		assert.Equal(t, `<root><p a="1">abc</p><p a="2">def</p></root>`, tree.ToXML())
	})

	t.Run("a write that changed only a piece still has a reverse", func(t *testing.T) {
		root, tree := setup(t)
		tree.FindMarker(first).Set("a", "9", false, tick(10))
		style := operations.NewFlatTreeStyle(tree.CreatedAt(), first, []crdt.FlatAttrWrite{{Key: "a", Value: "3"}},
			last, tick(4))
		res, err := style.Execute(root, operations.OpSourceLocal, nil)
		require.NoError(t, err)
		assert.Equal(t, `<root><p a="9">abc</p><p a="3">def</p></root>`, tree.ToXML())
		reverse, ok := res.Reverse.(*operations.FlatTreeStyle)
		require.True(t, ok)
		reverses, err := reverse.ExpandUndo(root)
		require.NoError(t, err)
		require.Len(t, reverses, 1)
		assert.True(t, reverses[0].MarkerID().Equal(second))
		reverses[0].SetExecutedAt(tick(11))
		_, err = reverses[0].Execute(root, operations.OpSourceUndoRedo, nil)
		require.NoError(t, err)
		assert.Equal(t, `<root><p a="9">abc</p><p a="2">def</p></root>`, tree.ToXML())
	})
}
