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

package yson_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/yson"
)

var ysonFlatRules = []json.FlatTreeRule{
	{NodeType: "doc", Content: "(p | table)*"},
	{NodeType: "p", Content: "text*", Marks: "bold"},
	{NodeType: "table", Content: "tr+", TableRole: "table"},
	{NodeType: "tr", Content: "td+", TableRole: "row"},
	{NodeType: "td", Content: "body", TableRole: "cell"},
	{NodeType: "body", Content: "p+", Scoped: true},
}

func TestYSONFlatTree(t *testing.T) {
	newDoc := func(rules []json.FlatTreeRule) *document.Document {
		doc := document.New("yson-flat")
		require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewFlatTreeWithOptions("t", json.TreeNode{Type: "doc", Children: []json.TreeNode{
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: `say "Tree(1)"`}}},
				// a table without its body: the view fills it in
				{Type: "table", Children: []json.TreeNode{{Type: "tr", Children: []json.TreeNode{{Type: "td"}}}}},
			}}, json.FlatTreeOptions{Rules: rules})
			return nil
		}))
		return doc
	}

	t.Run("text round trip with rules", func(t *testing.T) {
		doc := newDoc(ysonFlatRules)
		root, err := yson.FromCRDT(doc.RootObject())
		require.NoError(t, err)
		obj := root.(yson.Object)
		ft, ok := obj["t"].(yson.FlatTree)
		require.True(t, ok, "a FlatTree is not turned into a Tree")
		assert.Equal(t, ysonFlatRules, ft.Rules)

		text, err := obj.Marshal()
		require.NoError(t, err)
		assert.Equal(t, `{"t":FlatTree({"root":{"type":"doc","children":[`+
			`{"type":"p","children":[{"type":"text","value":"say \"Tree(1)\""}]},`+
			`{"type":"table","children":[{"type":"tr","children":[{"type":"td","children":[`+
			`{"type":"body","children":[{"type":"p","children":[]}]}]}]}]}]},"rules":[`+
			`{"node_type":"doc","content":"(p | table)*","marks":"","group":""},`+
			`{"node_type":"p","content":"text*","marks":"bold","group":""},`+
			`{"node_type":"table","content":"tr+","marks":"","group":"","table_role":"table"},`+
			`{"node_type":"tr","content":"td+","marks":"","group":"","table_role":"row"},`+
			`{"node_type":"td","content":"body","marks":"","group":"","table_role":"cell"},`+
			`{"node_type":"body","content":"p+","marks":"","group":"","scoped":true}]})}`, text)

		var parsed yson.Object
		require.NoError(t, yson.Unmarshal(text, &parsed))
		assert.Equal(t, obj, parsed)

		// SetYSON builds a FlatTree with the same rules and view
		rebuilt := document.New("yson-flat")
		require.NoError(t, rebuilt.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetYSON(parsed)
			return nil
		}))
		got, ok := rebuilt.RootObject().Get("t").(*crdt.FlatTree)
		require.True(t, ok)
		assert.Equal(t, ysonFlatRules, got.Rules())
		assert.Equal(t, doc.Root().GetFlatTree("t").ToXML(), got.ToXML())
		again, err := yson.FromCRDT(rebuilt.RootObject())
		require.NoError(t, err)
		againText, err := again.(yson.Object).Marshal()
		require.NoError(t, err)
		assert.Equal(t, text, againText)

		// in an array too, and as the top-level element
		arr := yson.Array{ft}
		arrText, err := arr.Marshal()
		require.NoError(t, err)
		var parsedArr yson.Array
		require.NoError(t, yson.Unmarshal(arrText, &parsedArr))
		assert.Equal(t, arr, parsedArr)
		ftText, err := ft.Marshal()
		require.NoError(t, err)
		var parsedFT yson.FlatTree
		require.NoError(t, yson.Unmarshal(ftText, &parsedFT))
		assert.Equal(t, ft, parsedFT)
	})

	t.Run("no rules: none written", func(t *testing.T) {
		doc := newDoc(nil)
		root, err := yson.FromCRDT(doc.RootObject())
		require.NoError(t, err)
		text, err := root.(yson.Object).Marshal()
		require.NoError(t, err)
		assert.NotContains(t, text, "rules")
		var parsed yson.Object
		require.NoError(t, yson.Unmarshal(text, &parsed))
		assert.Equal(t, root, parsed)
		assert.Nil(t, parsed["t"].(yson.FlatTree).Rules)
	})

	t.Run("bad input is refused", func(t *testing.T) {
		for name, text := range map[string]string{
			"unparsable content": `{"t":FlatTree({"root":{"type":"doc"},"rules":[{"node_type":"p","content":"(text"}]})}`,
			"bad table role":     `{"t":FlatTree({"root":{"type":"doc"},"rules":[{"node_type":"p","table_role":"col"}]})}`,
			"unknown rule key":   `{"t":FlatTree({"root":{"type":"doc"},"rules":[{"node_type":"p","contents":""}]})}`,
			"scoped not a bool":  `{"t":FlatTree({"root":{"type":"doc"},"rules":[{"node_type":"p","scoped":"yes"}]})}`,
			"unknown key":        `{"t":FlatTree({"root":{"type":"doc"},"schema":[]})}`,
			"no root":            `{"t":FlatTree({"rules":[]})}`,
			"no argument":        `{"t":FlatTree()}`,
		} {
			t.Run(name, func(t *testing.T) {
				var obj yson.Object
				assert.ErrorIs(t, yson.Unmarshal(text, &obj), yson.ErrInvalidYSON)
			})
		}
		bad := yson.Object{"t": yson.FlatTree{Root: yson.TreeNode{Type: "doc"},
			Rules: []yson.FlatTreeRule{{NodeType: "p", Content: "+"}}}}
		assert.ErrorIs(t, bad.Validate(), yson.ErrInvalidYSON)
	})
}
