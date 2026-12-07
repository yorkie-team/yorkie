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

package converter_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

var flatActor, _ = time.ActorIDFromHex("000000000000000000000001")

func flatTick(lamport int64) *time.Ticket {
	return time.NewTicket(lamport, 0, flatActor)
}

// flatSample builds a FlatTree whose tokens use every stored field: a table
// cell with a column key and attributes, a materialized marker anchored
// after a token and one at the start of the document, a deepening split copy
// at a stored level below 1, a
// pending range write, a scoped run and a ghost.
func flatSample(t *testing.T) *crdt.FlatTree {
	t.Helper()
	created := flatTick(1)
	mk := func(typ string, level crdt.FlatLevel) *crdt.FlatMarker {
		return crdt.NewFlatMarker(typ, level)
	}
	start := mk("p", crdt.IntLevel(1))
	start.Materialized = &crdt.FlatAnchor{}
	cell := mk("td", crdt.IntLevel(3))
	cell.ColKey = "1:0:col"
	cell.Attrs = []*crdt.FlatAttr{{Key: "k", Value: "v", UpdatedAt: flatTick(1)}}
	after := mk("p", crdt.IntLevel(4))
	after.Materialized = &crdt.FlatAnchor{ID: crdt.NewRGATreeSplitNodeID(created, 2), After: true}
	keyed := mk("li", crdt.IntLevel(-1))
	keyed.Materialized = &crdt.FlatAnchor{ID: crdt.NewRGATreeSplitNodeID(created, 9)}
	keyed.DeepenEnd = crdt.NewRGATreeSplitNodeID(created, 10)
	keyed.SplitOf = crdt.NewRGATreeSplitNodeID(created, 3)
	tokens := []crdt.FlatToken{
		{Marker: start}, {Char: 'a'}, {Char: '😀'},
		{Marker: mk("table", crdt.IntLevel(1))}, {Marker: mk("tr", crdt.IntLevel(2))},
		{Marker: cell}, {Marker: after}, {Char: 'b'},
		{Marker: keyed}, {Char: 'c'}, {Char: 'd'},
	}
	tree := crdt.NewFlatTree(created, tokens, "root")
	require.NoError(t, tree.SetRules(flatSampleRules))

	// a range write on the cell, still pending
	cellID := crdt.NewRGATreeSplitNodeID(created, 5)
	_, pairs, _ := tree.SetAttrs(cellID, []crdt.FlatAttrWrite{{Key: "x", Value: "1"}, {Key: "k", Removed: true}},
		flatTick(2), crdt.NewRGATreeSplitNodeID(created, 7))
	require.Len(t, pairs, 1)

	// a run inserted under the cell's scope
	pos := crdt.NewRGATreeSplitNodePos(crdt.NewRGATreeSplitNodeID(created, 0), 8)
	_, _, _, err := tree.Edit(pos, pos, crdt.NewFlatTokens([]crdt.FlatToken{{Char: 'z'}}, cellID), flatTick(3), nil)
	require.NoError(t, err)

	// remove "cd" and strip it to a ghost
	tail := crdt.NewRGATreeSplitNodeID(created, 8)
	from, end := crdt.NewRGATreeSplitNodePos(tail, 1), crdt.NewRGATreeSplitNodePos(tail, 3)
	removed, _, _, err := tree.Edit(from, end, nil, flatTick(4), nil)
	require.NoError(t, err)
	for _, pair := range removed {
		_, err := pair.Parent.(crdt.GCSizedParent).PurgeSized(pair.Child)
		require.NoError(t, err)
	}
	return tree
}

// flatSampleRules is the view schema of the sample: a grid, a scoped type
// and every field of a rule.
var flatSampleRules = []crdt.FlatTreeRule{
	{NodeType: "root", Content: "(p | table)*"},
	{NodeType: "p", Content: "text*", Marks: "bold", Group: "block"},
	{NodeType: "table", Content: "tr+", Group: "block", TableRole: crdt.FlatTableRoleTable},
	{NodeType: "tr", Content: "td+", TableRole: crdt.FlatTableRoleRow},
	{NodeType: "td", Content: "p+", TableRole: crdt.FlatTableRoleCell},
	{NodeType: "li", Content: "p+", Scoped: true},
}

func flatRoundTrip(t *testing.T, tree *crdt.FlatTree) *crdt.FlatTree {
	t.Helper()
	obj := crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket)
	obj.Set("t", tree)
	bytes, err := converter.ObjectToBytes(obj)
	require.NoError(t, err)
	decoded, err := converter.BytesToObject(bytes)
	require.NoError(t, err)
	out, ok := decoded.Get("t").(*crdt.FlatTree)
	require.True(t, ok)
	return out
}

func TestFlatTreeSnapshot(t *testing.T) {
	tree := flatSample(t)
	got := flatRoundTrip(t, tree)

	assert.Equal(t, tree.ToTestString(), got.ToTestString())
	assert.Equal(t, tree.MarshalTokens(), got.MarshalTokens())
	assert.Equal(t, tree.DataSize(), got.DataSize())
	assert.Equal(t, flatSampleRules, got.Rules())
	assert.Equal(t, tree.Schema(), got.Schema())
	assert.Equal(t, tree.ToXML(), got.ToXML())
	assert.Equal(t, len(tree.GCPairs()), len(got.GCPairs()), "the pending range write comes back as GC")

	ghosts, scoped := 0, 0
	for _, node := range got.Nodes() {
		if node.Value().Ghost {
			ghosts++
		}
		if node.Value().Scope != nil {
			scoped++
		}
	}
	assert.Equal(t, 1, ghosts)
	assert.Equal(t, 1, scoped)

	cell := got.FindMarker(crdt.NewRGATreeSplitNodeID(flatTick(1), 5))
	require.NotNil(t, cell)
	assert.Equal(t, "1:0:col", cell.ColKey)
	require.Len(t, cell.Pending, 1)
	assert.Equal(t, 0, flatTick(2).Compare(cell.Pending[0].Ticket))

	start := got.FindMarker(crdt.NewRGATreeSplitNodeID(flatTick(1), 0))
	require.NotNil(t, start.Materialized, "the start of the document is still materialized")
	assert.Nil(t, start.Materialized.ID)

	keyed := got.FindMarker(crdt.NewRGATreeSplitNodeID(flatTick(1), 8))
	assert.Equal(t, crdt.IntLevel(-1), keyed.Level())
	require.NotNil(t, keyed.DeepenEnd)
	assert.True(t, keyed.DeepenEnd.Equal(crdt.NewRGATreeSplitNodeID(flatTick(1), 10)))
	require.NotNil(t, keyed.SplitOf)
	assert.True(t, keyed.SplitOf.Equal(crdt.NewRGATreeSplitNodeID(flatTick(1), 3)))

	// a second trip gives the same bytes
	obj := crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket)
	obj.Set("t", tree)
	a, err := converter.ObjectToBytes(obj)
	require.NoError(t, err)
	obj2 := crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket)
	obj2.Set("t", got)
	b, err := converter.ObjectToBytes(obj2)
	require.NoError(t, err)
	assert.Equal(t, a, b)
}

func TestFlatTreeOperations(t *testing.T) {
	created := flatTick(1)
	id := crdt.NewRGATreeSplitNodeID(created, 3)
	pos := crdt.NewRGATreeSplitNodePos(id, 1)
	marker := crdt.NewFlatMarker("p", crdt.IntLevel(2))
	marker.Materialized = &crdt.FlatAnchor{ID: id}
	marker.ColKey = "c"
	content := crdt.NewFlatTokens([]crdt.FlatToken{{Marker: marker}, {Char: 'x'}}, id)
	span := &crdt.FlatRestoreSpan{
		CreatedAt: created, Start: 2, End: 4,
		Value: crdt.NewFlatTokens([]crdt.FlatToken{{Char: 'a'}, {Char: 'b'}}, nil),
	}
	ops := []operations.Operation{
		operations.NewFlatTreeEdit(created, pos, pos, content, flatTick(5), nil, crdt.RestoreModeNone, nil),
		operations.NewFlatTreeEdit(created, pos, pos, nil, flatTick(6),
			[]*crdt.FlatRestoreSpan{span}, crdt.RestoreModeRestore, nil),
		operations.NewFlatTreeStyle(created, id, []crdt.FlatAttrWrite{{Key: "k", Value: "v"}, {Key: "r", Removed: true}},
			crdt.NewRGATreeSplitNodeID(created, 9), flatTick(7)),
		operations.NewFlatTreeStyle(created, id, []crdt.FlatAttrWrite{{Key: "k", Value: "w"}}, nil, flatTick(8)),
	}
	pbOps, err := converter.ToOperations(ops)
	require.NoError(t, err)
	assert.Nil(t, pbOps[0].GetFlatTreeEdit().GetContent().GetScope(), "an edit carries its scope outside the tokens")
	assert.NotNil(t, pbOps[0].GetFlatTreeEdit().GetScope())
	got, err := converter.FromOperations(pbOps)
	require.NoError(t, err)
	again, err := converter.ToOperations(got)
	require.NoError(t, err)
	for i := range pbOps {
		assert.True(t, proto.Equal(pbOps[i], again[i]), "op %d", i)
	}

	edit := got[0].(*operations.FlatTreeEdit)
	assert.True(t, edit.Content().Scope.Equal(id))
	assert.Equal(t, "c", edit.Content().Tokens[0].Marker.ColKey)
	assert.Equal(t, crdt.IntLevel(2), edit.Content().Tokens[0].Marker.Level())
	assert.Nil(t, got[3].(*operations.FlatTreeStyle).Last())
	assert.True(t, got[2].(*operations.FlatTreeStyle).Last().Equal(crdt.NewRGATreeSplitNodeID(created, 9)))
}

func TestFlatTreeRules(t *testing.T) {
	t.Run("a Set carries the rules", func(t *testing.T) {
		tree := crdt.NewFlatTree(flatTick(2), nil, "root")
		require.NoError(t, tree.SetRules(flatSampleRules))
		set := operations.NewSet(time.InitialTicket, "t", tree, flatTick(2))
		pbOps, err := converter.ToOperations([]operations.Operation{set})
		require.NoError(t, err)
		ops, err := converter.FromOperations(pbOps)
		require.NoError(t, err)
		got, ok := ops[0].(*operations.Set).Value().(*crdt.FlatTree)
		require.True(t, ok)
		assert.Equal(t, flatSampleRules, got.Rules())
		assert.NotNil(t, got.Schema().Grid)
	})

	t.Run("a project schema's rules carry table_role and scoped", func(t *testing.T) {
		rules := []types.Rule{{Path: "$.t", Type: "yorkie.Tree", TreeNodes: []types.TreeNodeRule{
			{NodeType: "tr", Content: "td+", TableRole: "row"},
			{NodeType: "body", Content: "p+", Scoped: true},
			{NodeType: "p", Content: "text*", Marks: "bold", Group: "block"},
		}}}
		assert.Equal(t, rules, converter.FromRules(converter.ToRules(rules)))
	})

	t.Run("rules nested too deep are refused, not parsed", func(t *testing.T) {
		// The rules of a Set are parsed on the server's decode path; an
		// expression nested millions deep overflowed its stack.
		n := 1 << 20
		pbTree := &api.JSONElement_FlatTree{
			CreatedAt: converter.ToTimeTicket(flatTick(1)),
			RootType:  "root",
			Rules: []*api.TreeNodeRule{{
				NodeType: "x", Content: strings.Repeat("(", n) + "p" + strings.Repeat(")", n),
			}},
		}
		bytes, err := proto.Marshal(&api.JSONElement{Body: &api.JSONElement_FlatTree_{FlatTree: pbTree}})
		require.NoError(t, err)
		_, err = converter.FromOperations([]*api.Operation{{Body: &api.Operation_Set_{Set: &api.Operation_Set{
			ParentCreatedAt: converter.ToTimeTicket(time.InitialTicket),
			Key:             "t",
			Value: &api.JSONElementSimple{
				Type: api.ValueType_VALUE_TYPE_FLAT_TREE, Value: bytes, CreatedAt: converter.ToTimeTicket(flatTick(1)),
			},
			ExecutedAt: converter.ToTimeTicket(flatTick(1)),
		}}}})
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeRules)
	})

	t.Run("no rules stay none", func(t *testing.T) {
		got := flatRoundTrip(t, crdt.NewFlatTree(flatTick(1), nil, "root"))
		assert.Nil(t, got.Rules())
		assert.Nil(t, got.Schema())
	})

	t.Run("rules that make no schema are refused", func(t *testing.T) {
		for name, rules := range map[string][]*api.TreeNodeRule{
			"unparsable content": {{NodeType: "p", Content: "(text"}},
			"bad table role":     {{NodeType: "t", TableRole: "column"}},
			"partial grid":       {{NodeType: "tr", Content: "x+", TableRole: "row"}},
			"no node type":       {{Content: "p*"}},
		} {
			t.Run(name, func(t *testing.T) {
				pbTree := &api.JSONElement_FlatTree{
					CreatedAt: converter.ToTimeTicket(flatTick(1)),
					RootType:  "root",
					Rules:     rules,
				}
				bytes, err := proto.Marshal(&api.JSONElement{Body: &api.JSONElement_FlatTree_{FlatTree: pbTree}})
				require.NoError(t, err)
				_, err = converter.FromOperations([]*api.Operation{{Body: &api.Operation_Set_{Set: &api.Operation_Set{
					ParentCreatedAt: converter.ToTimeTicket(time.InitialTicket),
					Key:             "t",
					Value: &api.JSONElementSimple{
						Type:      api.ValueType_VALUE_TYPE_FLAT_TREE,
						CreatedAt: converter.ToTimeTicket(flatTick(1)),
						Value:     bytes,
					},
					ExecutedAt: converter.ToTimeTicket(flatTick(1)),
				}}}})
				assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeRules)
			})
		}
	})
}

func TestFlatTreeMarkerValidation(t *testing.T) {
	created := flatTick(1)
	encode := func(m *api.FlatTreeMarker) *api.Operation {
		return &api.Operation{Body: &api.Operation_FlatTreeEdit_{FlatTreeEdit: &api.Operation_FlatTreeEdit{
			ParentCreatedAt: converter.ToTimeTicket(created),
			From:            &api.TextNodePos{CreatedAt: converter.ToTimeTicket(created)},
			To:              &api.TextNodePos{CreatedAt: converter.ToTimeTicket(created)},
			ExecutedAt:      converter.ToTimeTicket(flatTick(2)),
			Content: &api.FlatTreeTokens{Tokens: []*api.FlatTreeToken{
				{Body: &api.FlatTreeToken_Marker{Marker: m}},
			}},
		}}}
	}
	for name, m := range map[string]*api.FlatTreeMarker{
		"deepen_end not materialized": {
			Type: "p", Level: 1, DeepenEnd: &api.TextNodeID{CreatedAt: converter.ToTimeTicket(created)},
		},
		"anchor after no token": {
			Type: "p", Level: 1,
			Materialized: &api.FlatTreeAnchor{After: true},
		},
		"pending without ticket": {
			Type: "p", Level: 1,
			PendingRanges: []*api.FlatTreePendingRange{{}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := converter.FromOperations([]*api.Operation{encode(m)})
			assert.Error(t, err)
		})
	}

	t.Run("a valid marker passes", func(t *testing.T) {
		m := &api.FlatTreeMarker{Type: "p", Level: 0, Materialized: &api.FlatTreeAnchor{},
			DeepenEnd: &api.TextNodeID{CreatedAt: converter.ToTimeTicket(created)}}
		_, err := converter.FromOperations([]*api.Operation{encode(m)})
		assert.NoError(t, err)
	})

	t.Run("a marker error names the marker", func(t *testing.T) {
		m := &api.FlatTreeMarker{Type: "p", Level: 1, Materialized: &api.FlatTreeAnchor{After: true}}
		_, err := converter.FromOperations([]*api.Operation{encode(m)})
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeMarker)
	})
}

func TestFlatTreeTokenValidation(t *testing.T) {
	created := flatTick(1)
	pbTick := converter.ToTimeTicket
	ghosts := func(n uint32) *api.FlatTreeToken {
		return &api.FlatTreeToken{Body: &api.FlatTreeToken_Ghost{Ghost: n}}
	}
	chars := func(s string) *api.FlatTreeToken {
		return &api.FlatTreeToken{Body: &api.FlatTreeToken_Chars{Chars: s}}
	}
	edit := func(content *api.FlatTreeTokens, spans ...*api.FlatTreeRestoreSpan) *api.Operation {
		pbEdit := &api.Operation_FlatTreeEdit{
			ParentCreatedAt: pbTick(created),
			From:            &api.TextNodePos{CreatedAt: pbTick(created)},
			To:              &api.TextNodePos{CreatedAt: pbTick(created)},
			ExecutedAt:      pbTick(flatTick(2)),
			Content:         content,
			RestoreSpans:    spans,
		}
		if len(spans) > 0 {
			pbEdit.RestoreMode = api.RestoreMode_RESTORE_MODE_RESTORE
		}
		return &api.Operation{Body: &api.Operation_FlatTreeEdit_{FlatTreeEdit: pbEdit}}
	}
	span := func(start, end int32, value *api.FlatTreeTokens) *api.FlatTreeRestoreSpan {
		return &api.FlatTreeRestoreSpan{CreatedAt: pbTick(created), Start: start, End: end, Value: value}
	}

	for name, op := range map[string]*api.Operation{
		// a ghost count asks for a token each before anything else is read
		"edit content asking for 2^32-1 ghosts": edit(&api.FlatTreeTokens{
			Tokens: []*api.FlatTreeToken{ghosts(^uint32(0))},
		}),
		"edit content asking for more tokens than the limit": edit(&api.FlatTreeTokens{
			Tokens: []*api.FlatTreeToken{ghosts(converter.MaxFlatTreeTokens + 1)},
		}),
		"ghost characters in edit content": edit(&api.FlatTreeTokens{
			Tokens: []*api.FlatTreeToken{chars("a"), ghosts(2)},
		}),
		"ghost flag on edit content": edit(&api.FlatTreeTokens{
			Ghost: true, Tokens: []*api.FlatTreeToken{chars("a")},
		}),
		"ghost characters in a restore span": edit(nil, span(0, 2, &api.FlatTreeTokens{
			Tokens: []*api.FlatTreeToken{ghosts(2)},
		})),
		"a restore span asking for 2^32-1 ghosts": edit(nil, span(0, 1<<30, &api.FlatTreeTokens{
			Tokens: []*api.FlatTreeToken{ghosts(^uint32(0))},
		})),
		"ghost flag on a restore span": edit(nil, span(0, 1, &api.FlatTreeTokens{
			Ghost: true, Tokens: []*api.FlatTreeToken{chars("a")},
		})),
		"a token without a body": edit(&api.FlatTreeTokens{
			Tokens: []*api.FlatTreeToken{{}},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := converter.FromOperations([]*api.Operation{op})
			assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
		})
	}

	t.Run("a restore span longer than its range is refused", func(t *testing.T) {
		op := edit(nil, span(0, 1, &api.FlatTreeTokens{Tokens: []*api.FlatTreeToken{chars("ab")}}))
		_, err := converter.FromOperations([]*api.Operation{op})
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
		// the refusal names the span's own limit, not the message's
		assert.ErrorContains(t, err, "more than 1 tokens")
	})

	snapshot := func(nodes ...*api.FlatTreeNode) []byte {
		bytes, err := proto.Marshal(&api.JSONElement{Body: &api.JSONElement_FlatTree_{
			FlatTree: &api.JSONElement_FlatTree{CreatedAt: pbTick(created), Nodes: nodes},
		}})
		require.NoError(t, err)
		return bytes
	}
	node := func(offset int32, removed bool, tokens ...*api.FlatTreeToken) *api.FlatTreeNode {
		n := &api.FlatTreeNode{
			Id:    &api.TextNodeID{CreatedAt: pbTick(created), Offset: offset},
			Value: &api.FlatTreeTokens{Tokens: tokens},
		}
		if removed {
			n.RemovedAt = pbTick(flatTick(3))
		}
		return n
	}
	set := func(key string, bytes []byte) *api.Operation {
		return &api.Operation{Body: &api.Operation_Set_{Set: &api.Operation_Set{
			ParentCreatedAt: pbTick(time.InitialTicket),
			Key:             key,
			Value: &api.JSONElementSimple{
				Type: api.ValueType_VALUE_TYPE_FLAT_TREE, Value: bytes, CreatedAt: pbTick(created),
			},
			ExecutedAt: pbTick(created),
		}}}
	}
	decodeTree := func(bytes []byte) error {
		_, err := converter.FromOperations([]*api.Operation{set("t", bytes)})
		return err
	}

	t.Run("a snapshot asking for 2^32-1 ghosts is refused", func(t *testing.T) {
		err := decodeTree(snapshot(node(0, true, ghosts(^uint32(0)))))
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
	})

	t.Run("the limit counts the tokens of every node of a snapshot", func(t *testing.T) {
		half := uint32(converter.MaxFlatTreeTokens/2 + 1)
		err := decodeTree(snapshot(node(0, true, ghosts(half)), node(int32(half), true, ghosts(half))))
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
	})

	// A few bytes of ghost count ask for many tokens, so the limit is one
	// for the whole message: trees that each stay under it could otherwise
	// add up to any number of tokens.
	t.Run("the limit counts the trees of every operation of a message", func(t *testing.T) {
		half := uint32(converter.MaxFlatTreeTokens/2 + 1)
		tree := snapshot(node(0, true, ghosts(half)))
		require.NoError(t, decodeTree(tree))
		_, err := converter.FromOperations([]*api.Operation{set("a", tree), set("b", tree)})
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
	})

	t.Run("the limit counts the trees of every change of a pack", func(t *testing.T) {
		half := uint32(converter.MaxFlatTreeTokens/2 + 1)
		tree := snapshot(node(0, true, ghosts(half)))
		change := func(lamport int64) *api.Change {
			return &api.Change{
				Id:         &api.ChangeID{ClientSeq: uint32(lamport), Lamport: lamport, ActorId: created.ActorIDBytes()},
				Operations: []*api.Operation{set("t", tree)},
			}
		}
		_, err := converter.FromChanges([]*api.Change{change(1)})
		require.NoError(t, err)
		_, err = converter.FromChanges([]*api.Change{change(1), change(2)})
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
	})

	t.Run("the limit counts the changes and the snapshot of a pack", func(t *testing.T) {
		half := uint32(converter.MaxFlatTreeTokens/2 + 1)
		root, err := proto.Marshal(&api.Snapshot{Root: &api.JSONElement{Body: &api.JSONElement_JsonObject{
			JsonObject: &api.JSONElement_JSONObject{CreatedAt: pbTick(time.InitialTicket), Nodes: []*api.RHTNode{{
				Key: "a",
				Element: &api.JSONElement{Body: &api.JSONElement_FlatTree_{FlatTree: &api.JSONElement_FlatTree{
					CreatedAt: pbTick(created), Nodes: []*api.FlatTreeNode{node(0, true, ghosts(half))},
				}}},
			}}},
		}}})
		require.NoError(t, err)
		pack, err := converter.FromChangePack(&api.ChangePack{
			DocumentKey: "k",
			Checkpoint:  &api.Checkpoint{ServerSeq: 1},
			Snapshot:    root,
			Changes: []*api.Change{{
				Id:         &api.ChangeID{ClientSeq: 1, Lamport: 1, ActorId: created.ActorIDBytes()},
				Operations: []*api.Operation{set("t", snapshot(node(0, true, ghosts(half))))},
			}},
		})
		require.NoError(t, err)
		err = document.New("k").ApplyChangePack(pack)
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
	})

	t.Run("a snapshot's budget is what its pack left, within bounds", func(t *testing.T) {
		root, err := proto.Marshal(&api.Snapshot{Root: &api.JSONElement{Body: &api.JSONElement_JsonObject{
			JsonObject: &api.JSONElement_JSONObject{CreatedAt: pbTick(time.InitialTicket), Nodes: []*api.RHTNode{{
				Key: "a",
				Element: &api.JSONElement{Body: &api.JSONElement_FlatTree_{FlatTree: &api.JSONElement_FlatTree{
					CreatedAt: pbTick(created), Nodes: []*api.FlatTreeNode{node(0, true, ghosts(2))},
				}}},
			}}},
		}}})
		require.NoError(t, err)
		_, _, err = converter.BytesToSnapshotAfter(root, converter.MaxFlatTreeTokens-2)
		require.NoError(t, err)
		// more spent than the budget holds leaves nothing, not a wrap
		_, _, err = converter.BytesToSnapshotAfter(root, converter.MaxFlatTreeTokens+5)
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
		_, _, err = converter.BytesToSnapshotAfter(root, -5)
		require.NoError(t, err)
	})

	t.Run("the limit counts the trees of a whole snapshot", func(t *testing.T) {
		half := uint32(converter.MaxFlatTreeTokens/2 + 1)
		pbTree := func() *api.JSONElement {
			return &api.JSONElement{Body: &api.JSONElement_FlatTree_{FlatTree: &api.JSONElement_FlatTree{
				CreatedAt: pbTick(created), Nodes: []*api.FlatTreeNode{node(0, true, ghosts(half))},
			}}}
		}
		root := func(keys ...string) []byte {
			var members []*api.RHTNode
			for _, key := range keys {
				members = append(members, &api.RHTNode{Key: key, Element: pbTree()})
			}
			bytes, err := proto.Marshal(&api.Snapshot{Root: &api.JSONElement{Body: &api.JSONElement_JsonObject{
				JsonObject: &api.JSONElement_JSONObject{Nodes: members, CreatedAt: pbTick(time.InitialTicket)},
			}}})
			require.NoError(t, err)
			return bytes
		}
		_, _, err := converter.BytesToSnapshot(root("a"))
		require.NoError(t, err)
		_, _, err = converter.BytesToSnapshot(root("a", "b"))
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
	})

	t.Run("a ghost on a live node of a snapshot is refused", func(t *testing.T) {
		err := decodeTree(snapshot(node(0, false, ghosts(2))))
		assert.ErrorIs(t, err, converter.ErrInvalidFlatTreeTokens)
	})

	t.Run("a ghost on a removed node of a snapshot passes", func(t *testing.T) {
		assert.NoError(t, decodeTree(snapshot(node(0, true, chars("a")), node(1, true, ghosts(2)))))
	})
}
