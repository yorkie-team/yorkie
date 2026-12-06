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
	assert.False(t, crdt.FlatTokensCanRefillForTest(ghost, source, 0))
	assert.Error(t, crdt.FlatTokensRefillForTest(ghost, source, 0))
	assert.True(t, ghost.Ghost, "a run with a ghost left stays a ghost")

	full := crdt.NewFlatTokens([]crdt.FlatToken{{Char: 'x'}, {Char: 'b'}, {Char: 'c'}}, nil)
	assert.True(t, crdt.FlatTokensCanRefillForTest(ghost, full, 1))
	assert.NoError(t, crdt.FlatTokensRefillForTest(ghost, full, 1))
	assert.False(t, ghost.Ghost)
	assert.Equal(t, "bc", ghost.String())
}

func TestFlatTreePendingRange(t *testing.T) {
	tree := crdt.NewFlatTree(tick(1), flatParas("abc", "def"), "root")
	markerID := crdt.NewRGATreeSplitNodeID(tick(1), 0)
	last := crdt.NewRGATreeSplitNodeID(tick(1), 4)

	writes := []crdt.FlatAttrWrite{{Key: "k", Value: "v"}}
	prev, pairs, grew := tree.SetAttrs(markerID, writes, tick(2), last)
	assert.Equal(t, []crdt.FlatAttrWrite{{Key: "k", Removed: true}}, prev)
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
