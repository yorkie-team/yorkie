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
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/document/yson"
	"github.com/yorkie-team/yorkie/test/helper"
)

func flatParas(texts ...string) json.TreeNode {
	root := json.TreeNode{Type: "root"}
	for _, s := range texts {
		root.Children = append(root.Children, json.TreeNode{
			Type: "p", Children: []json.TreeNode{{Type: "text", Value: s}},
		})
	}
	return root
}

// deliverEncoded is deliverChanges through the wire encoding: the changes
// the receiver applies are the ones the converter decodes.
func deliverEncoded(t *testing.T, from, to *document.Document) {
	t.Helper()
	pack := from.CreateChangePack()
	pbPack, err := converter.ToChangePack(pack)
	require.NoError(t, err)
	decoded, err := converter.FromChangePack(pbPack)
	require.NoError(t, err)
	require.NoError(t, to.ApplyChangePack(change.NewPack(
		pack.DocumentKey, change.NewCheckpoint(0, 0), decoded.Changes, time.InitialVersionVector, nil,
	)))
	require.NoError(t, from.ApplyChangePack(change.NewPack(
		pack.DocumentKey, pack.Checkpoint, nil, time.InitialVersionVector, nil,
	)))
}

func flatXML(d *document.Document, key string) string {
	return d.Root().GetFlatTree(key).ToXML()
}

func TestFlatTreeAlongsideTree(t *testing.T) {
	d := document.New("flat-and-tree")
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewTree("t", flatParas("ab", "cd"))
		r.SetNewFlatTree("f", flatParas("ab", "cd"))
		return nil
	}))
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		for _, edit := range []func(from, to int, content *json.TreeNode, split int) bool{
			r.GetTree("t").Edit, r.GetFlatTree("f").Edit,
		} {
			edit(2, 2, &json.TreeNode{Type: "text", Value: "x"}, 0)
			edit(3, 3, nil, 1)
		}
		r.GetTree("t").Style(0, 1, map[string]string{"bold": "true"})
		r.GetFlatTree("f").Style(0, 1, map[string]string{"bold": "true"})
		return nil
	}))

	tree, flat := d.Root().GetTree("t"), d.Root().GetFlatTree("f")
	assert.Equal(t, `<root><p bold="true">ax</p><p>b</p><p>cd</p></root>`, flat.ToXML())
	assert.Equal(t, tree.ToXML(), flat.ToXML())
	assert.Equal(t, tree.Len(), flat.Len())
	assert.Equal(t,
		`{"type":"root","children":[`+
			`{"type":"p","children":[{"type":"text","value":"ax"}],"attributes":{"bold":"true"}},`+
			`{"type":"p","children":[{"type":"text","value":"b"}]},`+
			`{"type":"p","children":[{"type":"text","value":"cd"}]}]}`,
		flat.Marshal(), "the document JSON keeps the attributes")

	y, err := yson.FromCRDT(d.RootObject().Get("f"))
	require.NoError(t, err)
	require.IsType(t, yson.FlatTree{}, y, "a FlatTree stays a FlatTree in YSON")
	ft := y.(yson.FlatTree)
	root, err := ft.Root.Marshal()
	require.NoError(t, err)
	assert.Equal(t,
		`{"type":"root","children":[`+
			`{"type":"p","attrs":{"bold":"true"},"children":[{"type":"text","value":"ax"}]},`+
			`{"type":"p","children":[{"type":"text","value":"b"}]},`+
			`{"type":"p","children":[{"type":"text","value":"cd"}]}]}`,
		root, "its root is written as a Tree's")
}

func TestFlatTreeSync(t *testing.T) {
	d1, d2 := document.New("flat-sync"), document.New("flat-sync")
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("f", flatParas("abc"))
		return nil
	}))
	deliverEncoded(t, d1, d2)

	// d1 types after a and splits after b; d2 styles the paragraph, and the
	// part d1 split off gets the style too
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(2, 2, &json.TreeNode{Type: "text", Value: "x"}, 0)
		r.GetFlatTree("f").Edit(4, 4, nil, 1)
		return nil
	}))
	require.NoError(t, d2.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Style(0, 1, map[string]string{"k": "v"})
		return nil
	}))
	deliverEncoded(t, d1, d2)
	deliverEncoded(t, d2, d1)
	assert.Equal(t, `<root><p k="v">axb</p><p k="v">c</p></root>`, flatXML(d1, "f"))
	assert.Equal(t, flatXML(d1, "f"), flatXML(d2, "f"))

	// a snapshot reads back the same tree, pending range write included
	bytes, err := converter.SnapshotToBytes(d1.RootObject(), nil)
	require.NoError(t, err)
	obj, _, err := converter.BytesToSnapshot(bytes)
	require.NoError(t, err)
	got, ok := obj.Get("f").(*crdt.FlatTree)
	require.True(t, ok)
	assert.Equal(t, flatXML(d1, "f"), got.ToXML())
	assert.Equal(t, d1.RootObject().Get("f").(*crdt.FlatTree).MarshalTokens(), got.MarshalTokens())
}

func TestFlatTreeUndoAfterGC(t *testing.T) {
	d1, d2 := document.New("flat-undo-gc"), document.New("flat-undo-gc")
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("f", flatParas("abc", "def"))
		return nil
	}))
	deliverEncoded(t, d1, d2)
	require.NoError(t, d1.ClearHistory())

	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(2, 3, nil, 0)
		return nil
	}, "remove b"))
	deliverEncoded(t, d1, d2)
	assert.Equal(t, "<root><p>ac</p><p>def</p></root>", flatXML(d2, "f"))

	// every replica knows the removal: both collect it, leaving a ghost
	vector := helper.MaxVersionVector(d1.ActorID(), d2.ActorID())
	assert.Equal(t, 1, d1.GarbageCollect(vector))
	assert.Equal(t, 1, d2.GarbageCollect(vector))

	require.NoError(t, d1.Undo())
	deliverEncoded(t, d1, d2)
	assert.Equal(t, "<root><p>abc</p><p>def</p></root>", flatXML(d1, "f"))
	assert.Equal(t, "<root><p>abc</p><p>def</p></root>", flatXML(d2, "f"))

	require.NoError(t, d1.Redo())
	deliverEncoded(t, d1, d2)
	assert.Equal(t, "<root><p>ac</p><p>def</p></root>", flatXML(d1, "f"))
	assert.Equal(t, "<root><p>ac</p><p>def</p></root>", flatXML(d2, "f"))
}

// TestFlatTreeDeepenCost checks that making a virtual node real writes one
// marker however many real markers it holds (they are deepened, not
// rewritten), and that a replica receiving it builds the same view.
func TestFlatTreeDeepenCost(t *testing.T) {
	rules := []json.FlatTreeRule{
		{NodeType: "ul", Content: "li+"},
		{NodeType: "li", Content: "(p | ul)+"},
		{NodeType: "img"},
	}
	const n = 2000
	p := json.TreeNode{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "y"}}}
	for range n {
		p.Children = append(p.Children, json.TreeNode{Type: "img"})
	}
	// a paragraph in a list without an item: the virtual item holds it
	init := json.TreeNode{Type: "root", Children: []json.TreeNode{{Type: "ul", Children: []json.TreeNode{p}}}}
	d1, d2 := document.New("deepen-cost"), document.New("deepen-cost")
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTreeWithOptions("f", init, json.FlatTreeOptions{Rules: rules})
		return nil
	}))
	deliverEncoded(t, d1, d2)
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Style(1, 2, map[string]string{"k": "v"})
		return nil
	}))
	pack := d1.CreateChangePack()
	pb, err := converter.ToChangePack(pack)
	require.NoError(t, err)
	markers := 0
	for _, c := range pb.Changes {
		for _, op := range c.Operations {
			if e := op.GetFlatTreeEdit(); e != nil {
				markers += len(e.Content.Tokens)
			}
		}
	}
	assert.Equal(t, 1, markers, "one marker for the item, none rewritten inside")
	deliverEncoded(t, d1, d2)
	assert.Equal(t, flatXML(d1, "f"), flatXML(d2, "f"))
	assert.Contains(t, flatXML(d2, "f"), `<ul><li k="v"><p>y<img></img>`)
}

// waffleRules is a WaffleBase-shaped view schema: a table is a block (as a
// paragraph is) holding rows, so no type has the table role and a table is
// told by the rows it holds.
var waffleRules = []json.FlatTreeRule{
	{NodeType: "doc", Content: "block+"},
	{NodeType: "block", Content: "(inline | row)*"},
	{NodeType: "inline", Content: "text*"},
	{NodeType: "row", Content: "cell+", TableRole: crdt.FlatTableRoleRow},
	{NodeType: "cell", Content: "block+", TableRole: crdt.FlatTableRoleCell},
}

// TestFlatTreeGridWithoutTableType checks a grid whose table has no type of
// its own: rows of unequal cells are padded, and a column inserted
// concurrently with a row leaves the table rectangular.
func TestFlatTreeGridWithoutTableType(t *testing.T) {
	cell := func(v string) json.TreeNode {
		return json.TreeNode{Type: "cell", Children: []json.TreeNode{{Type: "block", Children: []json.TreeNode{
			{Type: "inline", Children: []json.TreeNode{{Type: "text", Value: v}}},
		}}}}
	}
	row := func(cells ...json.TreeNode) json.TreeNode { return json.TreeNode{Type: "row", Children: cells} }
	init := json.TreeNode{Type: "doc", Children: []json.TreeNode{
		{Type: "block", Attributes: map[string]string{"type": "table"}, Children: []json.TreeNode{
			row(cell("a"), cell("b")),
			row(cell("c")),
		}},
	}}
	const (
		blockA = `<cell><block><inline>a</inline></block></cell>`
		blockB = `<cell><block><inline>b</inline></block></cell>`
		blockC = `<cell><block><inline>c</inline></block></cell>`
		empty  = `<cell><block></block></cell>`
	)
	newDoc := func(actor string) *document.Document {
		d := document.New("waffle-grid")
		id, err := time.ActorIDFromHex(actor)
		require.NoError(t, err)
		d.SetActor(id)
		return d
	}
	d1, d2 := newDoc("000000000000000000000001"), newDoc("000000000000000000000002")
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTreeWithOptions("t", init, json.FlatTreeOptions{Rules: waffleRules})
		return nil
	}))
	deliverEncoded(t, d1, d2)
	padded := `<doc><block type="table"><row>` + blockA + blockB + `</row><row>` + blockC + empty + `</row></block></doc>`
	assert.Equal(t, padded, flatXML(d1, "t"), "the short row is padded")
	assert.Equal(t, padded, flatXML(d2, "t"))

	// d1 inserts a column before the first; d2 appends a row of two cells,
	// which takes the columns of the row before it and gets the new one
	// padded.
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		tr := r.GetFlatTree("t")
		tr.EditByPath([]int{0, 0, 0}, []int{0, 0, 0}, &json.TreeNode{Type: "cell", Children: []json.TreeNode{
			{Type: "block"},
		}}, 0)
		tr.EditByPath([]int{0, 1, 0}, []int{0, 1, 0}, &json.TreeNode{Type: "cell", Children: []json.TreeNode{
			{Type: "block"},
		}}, 0)
		return nil
	}))
	require.NoError(t, d2.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("t").EditByPath([]int{0, 2}, []int{0, 2}, &json.TreeNode{Type: "row", Children: []json.TreeNode{
			cell("d"), cell("e"),
		}}, 0)
		return nil
	}))
	deliverEncoded(t, d1, d2)
	deliverEncoded(t, d2, d1)
	assert.Equal(t, flatXML(d1, "t"), flatXML(d2, "t"))
	assert.Equal(t, `<doc><block type="table">`+
		`<row>`+empty+blockA+blockB+`</row>`+
		`<row>`+empty+blockC+empty+`</row>`+
		`<row>`+empty+`<cell><block><inline>d</inline></block></cell><cell><block><inline>e</inline></block></cell></row>`+
		`</block></doc>`, flatXML(d1, "t"), "every row has three cells")
}

// TestFlatTreePositionAfterSplit checks that the position after a token a
// kept view still holds names the piece of the node the token is in now,
// not the node it was read from before a later edit split it: the same
// edit is written the same whatever the view's history.
func TestFlatTreePositionAfterSplit(t *testing.T) {
	d := document.New("flat-position")
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("f", flatParas("abc", "def"))
		return nil
	}))
	// typing after "a" splits the run of tokens after a view of them was
	// kept
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(2, 2, &json.TreeNode{Type: "text", Value: "x"}, 0)
		return nil
	}))
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(4, 4, nil, 1)
		return nil
	}))
	pack := d.CreateChangePack()
	last := pack.Changes[len(pack.Changes)-1].Operations()
	edit, ok := last[len(last)-1].(*operations.FlatTreeEdit)
	require.True(t, ok)
	// the split after "b" is offset 1 of the piece that starts at "b"
	// (offset 3 of the run: p, text, a, b, c)
	assert.Equal(t, 3, edit.From().ID().Offset())
	assert.Equal(t, 1, edit.From().RelativeOffset())
	assert.Equal(t, `<root><p>axb</p><p>c</p><p>def</p></root>`, flatXML(d, "f"))
}
