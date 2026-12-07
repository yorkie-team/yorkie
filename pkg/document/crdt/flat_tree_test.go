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

package crdt_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/errors"
)

// flatParas returns the tokens of paragraphs at level 1 holding texts, as
// they are written without a schema: a p marker, a text marker and the
// characters.
func flatParas(texts ...string) []crdt.FlatToken {
	var out []crdt.FlatToken
	for _, s := range texts {
		out = append(out,
			crdt.FlatToken{Marker: crdt.NewFlatMarker("p", crdt.IntLevel(1))},
			crdt.FlatToken{Marker: crdt.NewFlatMarker(crdt.FlatTextType, crdt.IntLevel(2))},
		)
		for _, r := range s {
			out = append(out, crdt.FlatToken{Char: r})
		}
	}
	return out
}

func TestFlatLevel(t *testing.T) {
	one, two := crdt.IntLevel(1), crdt.IntLevel(2)
	assert.Equal(t, -1, one.Compare(two))
	assert.Equal(t, 1, two.Compare(one))
	assert.Equal(t, 0, one.Compare(crdt.IntLevel(1)))
	assert.Equal(t, two, one.Next())
	assert.Equal(t, crdt.IntLevel(-1), one.Add(-2), "a stored level can be below 1")
}

func TestFlatTreeView(t *testing.T) {
	tree := crdt.NewFlatTree(tick(1), flatParas("ab", "cd"), "root")
	assert.Equal(t, "<root><p>ab</p><p>cd</p></root>", tree.ToXML())
	assert.Equal(t, 8, tree.View().Len())
}

func TestFlatTreeMaterializedFold(t *testing.T) {
	anchor := crdt.NewRGATreeSplitNodeID(tick(1), 5)
	mat := func(id *crdt.RGATreeSplitNodeID, after bool) crdt.FlatToken {
		m := crdt.NewFlatMarker("p", crdt.IntLevel(1))
		m.Materialized = &crdt.FlatAnchor{ID: id, After: after}
		return crdt.FlatToken{Marker: m}
	}
	chars := func(s string) []crdt.FlatToken {
		var out []crdt.FlatToken
		for _, r := range s {
			out = append(out, crdt.FlatToken{Char: r})
		}
		return out
	}
	build := func(tokens ...[]crdt.FlatToken) *crdt.FlatTree {
		var all []crdt.FlatToken
		for _, ts := range tokens {
			all = append(all, ts...)
		}
		return crdt.NewFlatTree(tick(1), all, "root")
	}

	t.Run("markers with one identity are one node", func(t *testing.T) {
		tree := build([]crdt.FlatToken{mat(anchor, false)}, chars("a"), []crdt.FlatToken{mat(anchor, false)}, chars("b"))
		assert.Equal(t, "<root><p>ab</p></root>", tree.ToXML())
	})

	t.Run("an anchor after a token is another identity", func(t *testing.T) {
		tree := build([]crdt.FlatToken{mat(anchor, false)}, chars("a"), []crdt.FlatToken{mat(anchor, true)}, chars("b"))
		assert.Equal(t, "<root><p>a</p><p>b</p></root>", tree.ToXML())
	})

	t.Run("the start of the document is an identity too", func(t *testing.T) {
		tree := build([]crdt.FlatToken{mat(nil, false)}, chars("a"), []crdt.FlatToken{mat(nil, false)}, chars("b"))
		assert.Equal(t, "<root><p>ab</p></root>", tree.ToXML())
	})
}

func TestFlatTreeUndoAfterGhostPurge(t *testing.T) {
	tree := crdt.NewFlatTree(tick(1), flatParas("abc"), "root")
	head := crdt.NewRGATreeSplitNodeID(tick(1), 0)

	// remove "b": tokens are p, text, a, b, c
	from, to := crdt.NewRGATreeSplitNodePos(head, 3), crdt.NewRGATreeSplitNodePos(head, 4)
	pairs, _, spans, err := tree.Edit(from, to, nil, tick(2), nil)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	assert.Equal(t, "<root><p>ac</p></root>", tree.ToXML())

	// GC keeps the removed run as a ghost and strips it in place; the span
	// holds its own copy.
	for _, pair := range pairs {
		parent, ok := pair.Parent.(crdt.GCSizedParent)
		require.True(t, ok)
		_, err := parent.PurgeSized(pair.Child)
		require.NoError(t, err)
	}
	assert.Equal(t, "b", spans[0].Value.String())
	assert.Empty(t, tree.GCPairs(), "a ghost is not garbage")

	_, _, _, _, err = tree.Restore(spans, tick(3), from)
	require.NoError(t, err)
	assert.Equal(t, "<root><p>abc</p></root>", tree.ToXML())
}

func TestFlatTreeRestoreRefusesWhatItCannotRefill(t *testing.T) {
	// A restore span whose value has no character where a ghost lost one
	// would leave a live run holding a ghost: invisible, never collected and
	// encoded differently. It is refused before anything changes.
	tree := crdt.NewFlatTree(tick(1), flatParas("abcd"), "root")
	head := crdt.NewRGATreeSplitNodeID(tick(1), 0)
	from, to := crdt.NewRGATreeSplitNodePos(head, 3), crdt.NewRGATreeSplitNodePos(head, 5)
	pairs, _, spans, err := tree.Edit(from, to, nil, tick(2), nil)
	require.NoError(t, err)
	require.Len(t, spans, 1)
	for _, pair := range pairs {
		_, err := pair.Parent.(crdt.GCSizedParent).PurgeSized(pair.Child)
		require.NoError(t, err)
	}
	xml, nodes, size := tree.ToXML(), tree.ToTestString(), tree.DataSize()

	for name, value := range map[string][]crdt.FlatToken{
		"a marker where a character was": {
			{Marker: crdt.NewFlatMarker("p", crdt.IntLevel(1))}, {Char: 'c'},
		},
		"a ghost where a character was": {{Char: 'b'}, {Ghost: true}},
		"fewer tokens than the span":    {{Char: 'b'}},
	} {
		t.Run(name, func(t *testing.T) {
			bad := []*crdt.FlatRestoreSpan{{
				CreatedAt: spans[0].CreatedAt, Start: spans[0].Start, End: spans[0].End,
				Value: crdt.NewFlatTokens(value, nil),
			}}
			assert.ErrorIs(t, tree.ValidateRestore(bad), crdt.ErrInvalidRestoreValue)
			untombstoned, recreated, still, diff, err := tree.Restore(bad, tick(3), from)
			assert.ErrorIs(t, err, crdt.ErrInvalidRestoreValue)
			// a client's bad operation, not a server failure
			assert.Equal(t, errors.ErrCodeInvalidArgument, errors.StatusOf(err))
			assert.Empty(t, untombstoned)
			assert.Empty(t, recreated)
			assert.Empty(t, still)
			assert.Zero(t, diff)
			assert.Equal(t, xml, tree.ToXML())
			assert.Equal(t, nodes, tree.ToTestString())
			assert.Equal(t, size, tree.DataSize())
		})
	}

	_, _, _, _, err = tree.Restore(spans, tick(4), from)
	require.NoError(t, err)
	assert.Equal(t, "<root><p>abcd</p></root>", tree.ToXML())
}

func TestFlatTokensRefill(t *testing.T) {
	ghost := crdt.NewFlatTokens([]crdt.FlatToken{{Ghost: true}, {Ghost: true}}, nil)
	ghost.Ghost = true
	source := crdt.NewFlatTokens([]crdt.FlatToken{{Char: 'a'}, {Marker: crdt.NewFlatMarker("p", crdt.IntLevel(1))}}, nil)
	assert.False(t, crdt.FlatTokensFitsForTest(ghost, source, 0))
	err := crdt.FlatTokensRefillForTest(ghost, source, 0)
	assert.ErrorIs(t, err, crdt.ErrInvalidRestoreValue)
	assert.Equal(t, errors.ErrCodeInvalidArgument, errors.StatusOf(err))
	assert.True(t, ghost.Ghost, "a run with a ghost left stays a ghost")

	full := crdt.NewFlatTokens([]crdt.FlatToken{{Char: 'x'}, {Char: 'b'}, {Char: 'c'}}, nil)
	assert.True(t, crdt.FlatTokensFitsForTest(ghost, full, 1))
	assert.NoError(t, crdt.FlatTokensRefillForTest(ghost, full, 1))
	assert.False(t, ghost.Ghost)
	assert.Equal(t, "bc", ghost.String())

	// the kinds are checked on any run, not only on a ghost's characters
	marker := crdt.NewFlatMarker("p", crdt.IntLevel(1))
	live := crdt.NewFlatTokens([]crdt.FlatToken{{Char: 'a'}, {Marker: marker}}, nil)
	assert.True(t, crdt.FlatTokensFitsForTest(live, source, 0))
	assert.False(t, crdt.FlatTokensFitsForTest(live, full, 1), "a character for a marker")
	assert.False(t, crdt.FlatTokensFitsForTest(full, source, 0), "a marker for a character")
	live.Ghost = true
	live.Tokens[0] = crdt.FlatToken{Ghost: true}
	assert.True(t, crdt.FlatTokensFitsForTest(live, source, 0), "a ghost keeps its kinds")
}

func TestFlatTreePendingRange(t *testing.T) {
	tree := crdt.NewFlatTree(tick(1), flatParas("abc", "def"), "root")
	markerID := crdt.NewRGATreeSplitNodeID(tick(1), 0)
	last := crdt.NewRGATreeSplitNodeID(tick(1), 4)

	writes := []crdt.FlatAttrWrite{{Key: "k", Value: "v"}}
	prevs, pairs, grew := tree.SetAttrs(markerID, writes, tick(2), last)
	require.Len(t, prevs, 1)
	assert.True(t, prevs[0].MarkerID.Equal(markerID))
	assert.Equal(t, []crdt.FlatAttrWrite{{Key: "k", Removed: true}}, prevs[0].Writes)
	require.Len(t, pairs, 1)
	assert.Equal(t, `<root><p k="v">abc</p><p>def</p></root>`, tree.ToXML())

	marker := tree.FindMarker(markerID)
	require.Len(t, marker.Pending, 1)
	assert.Equal(t, 0, tick(2).Compare(marker.Pending[0].Ticket))
	assert.Positive(t, grew.Live.Total())

	parent, ok := pairs[0].Parent.(crdt.GCSizedParent)
	require.True(t, ok)
	shrank, err := parent.PurgeSized(pairs[0].Child)
	require.NoError(t, err)
	assert.Empty(t, tree.FindMarker(markerID).Pending)
	assert.Negative(t, shrank.Live.Total())
	assert.Empty(t, tree.GCPairs())
	assert.Equal(t, `<root><p k="v">abc</p><p>def</p></root>`, tree.ToXML())
}

func TestFlatTreeRangeStylePrevs(t *testing.T) {
	// a paragraph split in two: the second marker is a piece of the first
	tokens := flatParas("ab", "cd")
	first, second := tokens[0].Marker, tokens[4].Marker
	first.Set("a", "5", false, tick(10))
	second.Set("a", "1", false, tick(1))
	second.SplitOf = crdt.NewRGATreeSplitNodeID(tick(1), 0)
	tree := crdt.NewFlatTree(tick(1), tokens, "root")
	firstID, secondID := crdt.NewRGATreeSplitNodeID(tick(1), 0), crdt.NewRGATreeSplitNodeID(tick(1), 4)

	// a range write older than the first marker's value reaches only the
	// piece: what it changed there is all an undo has to write back
	prevs, _, _ := tree.SetAttrs(firstID, []crdt.FlatAttrWrite{{Key: "a", Value: "3"}},
		tick(5), crdt.NewRGATreeSplitNodeID(tick(1), 7))
	require.Len(t, prevs, 1)
	assert.True(t, prevs[0].MarkerID.Equal(secondID))
	assert.Equal(t, []crdt.FlatAttrWrite{{Key: "a", Value: "1"}}, prevs[0].Writes)

	// a newer one changes both, each from its own value
	prevs, _, _ = tree.SetAttrs(firstID, []crdt.FlatAttrWrite{{Key: "a", Value: "4"}, {Key: "b", Value: "x"}},
		tick(11), crdt.NewRGATreeSplitNodeID(tick(1), 7))
	require.Len(t, prevs, 2)
	assert.True(t, prevs[0].MarkerID.Equal(firstID))
	assert.Equal(t, []crdt.FlatAttrWrite{{Key: "a", Value: "5"}, {Key: "b", Removed: true}}, prevs[0].Writes)
	assert.True(t, prevs[1].MarkerID.Equal(secondID))
	assert.Equal(t, []crdt.FlatAttrWrite{{Key: "a", Value: "3"}, {Key: "b", Removed: true}}, prevs[1].Writes)
}

func TestFlatTreeUndoTargets(t *testing.T) {
	// a paragraph split in three after a range write set a=3 on it at 5:
	// the second piece copied the write, the third was set since
	tokens := flatParas("ab", "cd", "ef")
	var ids []*crdt.RGATreeSplitNodeID
	for i, tok := range tokens {
		if tok.Marker != nil && tok.Marker.Type == "p" {
			ids = append(ids, crdt.NewRGATreeSplitNodeID(tick(1), i))
		}
	}
	require.Len(t, ids, 3)
	markers := []*crdt.FlatMarker{tokens[ids[0].Offset()].Marker, tokens[ids[1].Offset()].Marker,
		tokens[ids[2].Offset()].Marker}
	markers[0].Set("a", "3", false, tick(5))
	markers[1].Set("a", "3", false, tick(5))
	markers[2].Set("a", "2", false, tick(7))
	markers[1].SplitOf, markers[2].SplitOf = ids[0], ids[0]
	tree := crdt.NewFlatTree(tick(1), tokens, "root")

	// the write changed the first marker from 1: the copy gets that back,
	// the piece set since keeps its value
	undo := &crdt.FlatStyleUndo{Ticket: tick(5), Prevs: []crdt.FlatMarkerPrev{
		{MarkerID: ids[0], Writes: []crdt.FlatAttrWrite{{Key: "a", Value: "1"}}},
	}}
	targets := tree.UndoTargets(ids[0], nil, undo)
	require.Len(t, targets, 2)
	assert.True(t, targets[0].MarkerID.Equal(ids[0]))
	assert.True(t, targets[1].MarkerID.Equal(ids[1]))
	assert.Equal(t, []crdt.FlatAttrWrite{{Key: "a", Value: "1"}}, targets[1].Writes)

	// a piece the write changed gets its own previous value back, whatever
	// it holds now
	undo.Prevs = append(undo.Prevs, crdt.FlatMarkerPrev{
		MarkerID: ids[2], Writes: []crdt.FlatAttrWrite{{Key: "a", Value: "9"}},
	})
	targets = tree.UndoTargets(ids[0], nil, undo)
	require.Len(t, targets, 3)
	assert.True(t, targets[2].MarkerID.Equal(ids[2]))
	assert.Equal(t, []crdt.FlatAttrWrite{{Key: "a", Value: "9"}}, targets[2].Writes)

	// a write that did not change the first marker undoes no other piece
	undo.Prevs = undo.Prevs[1:]
	targets = tree.UndoTargets(ids[0], nil, undo)
	require.Len(t, targets, 1)
	assert.True(t, targets[0].MarkerID.Equal(ids[2]))
}

// TestFlatTreeUndoTargetsSplitPieces covers the pieces split off a marker
// a range style changed, after the style: each gets back what the marker
// it follows had before the style, and each write is a range up to the
// next piece, so a copy a concurrent split makes of the piece gets it too.
func TestFlatTreeUndoTargetsSplitPieces(t *testing.T) {
	// A (align=left) and its piece B (align=center) were styled right at 5
	// by one range write; B' was split off B since, copying the write.
	tokens := flatParas("ab", "cd", "ef")
	var ids []*crdt.RGATreeSplitNodeID
	for i, tok := range tokens {
		if tok.Marker != nil && tok.Marker.Type == "p" {
			ids = append(ids, crdt.NewRGATreeSplitNodeID(tick(1), i))
		}
	}
	require.Len(t, ids, 3)
	for _, id := range ids {
		tokens[id.Offset()].Marker.Set("align", "right", false, tick(5))
	}
	tokens[ids[1].Offset()].Marker.SplitOf = ids[0]
	tokens[ids[2].Offset()].Marker.SplitOf = ids[0]
	tree := crdt.NewFlatTree(tick(1), tokens, "root")
	last := crdt.NewRGATreeSplitNodeID(tick(1), len(tokens))

	left := []crdt.FlatAttrWrite{{Key: "align", Value: "left"}}
	center := []crdt.FlatAttrWrite{{Key: "align", Value: "center"}}
	undo := &crdt.FlatStyleUndo{Ticket: tick(5), Prevs: []crdt.FlatMarkerPrev{
		{MarkerID: ids[0], Writes: left},
		{MarkerID: ids[1], Writes: center},
	}}
	targets := tree.UndoTargets(ids[0], last, undo)
	require.Len(t, targets, 3)
	for i, want := range [][]crdt.FlatAttrWrite{left, center, center} {
		assert.True(t, targets[i].MarkerID.Equal(ids[i]))
		assert.Equal(t, want, targets[i].Writes, "piece %d", i)
	}
	assert.True(t, targets[0].Last.Equal(ids[1]))
	assert.True(t, targets[1].Last.Equal(ids[2]))
	assert.True(t, targets[2].Last.Equal(last))

	// A kept a value set since, so the style changed only B: B' still gets
	// B's previous value
	undo.Prevs = undo.Prevs[1:]
	targets = tree.UndoTargets(ids[0], last, undo)
	require.Len(t, targets, 2)
	assert.True(t, targets[0].MarkerID.Equal(ids[1]))
	assert.True(t, targets[1].MarkerID.Equal(ids[2]))
	assert.Equal(t, center, targets[1].Writes)
}

func TestFlatViewWrapping(t *testing.T) {
	rules := []crdt.FlatTreeRule{
		{NodeType: "root", Content: "(p | h1 | ul | table)*"},
		{NodeType: "p", Content: "(text | span | img)*"},
		{NodeType: "h1", Content: "(text | span | img)*"},
		{NodeType: "span", Content: "text*"},
		{NodeType: "ul", Content: "li+"},
		{NodeType: "li", Content: "(p | ul)+"},
		{NodeType: "table", Content: "tr+"},
		{NodeType: "tr", Content: "td+"},
		{NodeType: "td", Content: "p+"},
		{NodeType: "img"},
	}
	newTree := func(tokens []crdt.FlatToken) *crdt.FlatTree {
		tree := crdt.NewFlatTree(tick(1), tokens, "root")
		require.NoError(t, tree.SetRules(rules))
		return tree
	}
	block := func(types ...string) []crdt.FlatToken {
		var out []crdt.FlatToken
		for i, typ := range types {
			out = append(out, crdt.FlatToken{Marker: crdt.NewFlatMarker(typ, crdt.IntLevel(i+1))})
		}
		return append(out, crdt.FlatToken{Char: 'x'})
	}

	t.Run("text left at the root gets the default chain", func(t *testing.T) {
		tree := newTree(block(crdt.FlatTextType))
		assert.Equal(t, "<root><p>x</p></root>", tree.ToXML())
	})

	t.Run("a list item left at the root gets its list", func(t *testing.T) {
		tree := newTree(block("li", "p", crdt.FlatTextType))
		assert.Equal(t, "<root><ul><li><p>x</p></li></ul></root>", tree.ToXML())
	})

	t.Run("a list item left in a paragraph leaves it for a list", func(t *testing.T) {
		tokens := append(block("p", crdt.FlatTextType),
			crdt.FlatToken{Marker: crdt.NewFlatMarker("li", crdt.IntLevel(2))},
			crdt.FlatToken{Marker: crdt.NewFlatMarker("p", crdt.IntLevel(3))},
			crdt.FlatToken{Char: 'y'},
		)
		tree := newTree(tokens)
		assert.Equal(t, "<root><p>x</p><ul><li><p>y</p></li></ul></root>", tree.ToXML())
	})

	t.Run("an orphan cell gets its table and row", func(t *testing.T) {
		tree := newTree(block("td", "p", crdt.FlatTextType))
		assert.Equal(t, "<root><table><tr><td><p>x</p></td></tr></table></root>", tree.ToXML())
	})
}
