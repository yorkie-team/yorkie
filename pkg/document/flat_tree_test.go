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
	assert.IsType(t, yson.Tree{}, y, "YSON has one notation for both trees")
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
	crdt.FlatTestSchema = &crdt.FlatSchema{
		Accept:   map[string][]string{"ul": {"li"}, "li": {"p", "ul"}},
		Atomic:   map[string]bool{"img": true},
		Default:  map[string]string{"ul": "li", "li": "p"},
		Required: map[string]bool{"ul": true, "li": true},
	}
	defer func() { crdt.FlatTestSchema = nil }()
	const n = 2000
	p := json.TreeNode{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "y"}}}
	for range n {
		p.Children = append(p.Children, json.TreeNode{Type: "img"})
	}
	// a paragraph in a list without an item: the virtual item holds it
	init := json.TreeNode{Type: "root", Children: []json.TreeNode{{Type: "ul", Children: []json.TreeNode{p}}}}
	d1, d2 := document.New("deepen-cost"), document.New("deepen-cost")
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("f", init)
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
