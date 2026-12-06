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

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// withFlatViewCheck runs f in check mode: every view the block index gives
// is compared with a view built from scratch, and none may differ.
func withFlatViewCheck(t *testing.T, f func()) {
	t.Helper()
	crdt.SetFlatViewCheck(true)
	crdt.ResetFlatIndexStats()
	defer crdt.SetFlatViewCheck(false)
	f()
	st := crdt.FlatIndexStats()
	assert.Zero(t, st.Mismatches, st.Example)
	assert.Positive(t, st.Incremental, "the index updated views")
}

// flatIndexDoc makes a document holding the FlatTree f and a Tree t with
// the same content, edited alike.
func flatIndexDoc(t *testing.T, actor byte, init json.TreeNode, rules []json.FlatTreeRule) *document.Document {
	d := document.New("flat-index")
	d.SetActor(time.ActorID{actor})
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTreeWithOptions("f", init, json.FlatTreeOptions{Rules: rules})
		return nil
	}))
	return d
}

func flatUpdate(t *testing.T, d *document.Document, f func(tr *json.FlatTree)) {
	t.Helper()
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		f(r.GetFlatTree("f"))
		return nil
	}))
	tr := d.Root().GetFlatTree("f")
	require.Equal(t, tr.FlatView(tr.RootType()).ToXML(), tr.ToXML())
}

// TestFlatIndexSplitPiece checks that a change at the first token of a
// split piece rebuilds that token's block: the place right after the token
// before it is the end of the piece before, in another block.
func TestFlatIndexSplitPiece(t *testing.T) {
	t.Run("style after typing into an empty paragraph", func(t *testing.T) {
		withFlatViewCheck(t, func() {
			init := json.TreeNode{Type: "root", Children: []json.TreeNode{
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "ab"}}},
				{Type: "p"},
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "cd"}}},
			}}
			d := flatIndexDoc(t, 1, init, nil)
			flatUpdate(t, d, func(tr *json.FlatTree) {
				tr.Edit(3, 3, &json.TreeNode{Type: "text", Value: "y"}, 0)
			})
			flatUpdate(t, d, func(tr *json.FlatTree) {
				tr.Style(4, 7, map[string]string{"k": "v"})
			})
			assert.Equal(t, `<root><p k="v">aby</p><p k="v"></p><p>cd</p></root>`, flatXML(d, "f"))
		})
	})

	t.Run("merge at a split piece, undo and redo", func(t *testing.T) {
		withFlatViewCheck(t, func() {
			d := flatIndexDoc(t, 1, flatParas("ab", "cd", "ef"), nil)
			flatUpdate(t, d, func(tr *json.FlatTree) {
				tr.Edit(3, 3, &json.TreeNode{Type: "text", Value: "y"}, 0)
			})
			flatUpdate(t, d, func(tr *json.FlatTree) {
				tr.Style(5, 6, map[string]string{"k": "v"})
			})
			// Backspace at the start of the second paragraph, whose marker
			// is the first token of the piece the typing split off
			flatUpdate(t, d, func(tr *json.FlatTree) { tr.Edit(4, 6, nil, 0) })
			assert.Equal(t, `<root><p>abycd</p><p>ef</p></root>`, flatXML(d, "f"))
			require.NoError(t, d.Undo())
			assert.Equal(t, `<root><p>aby</p><p k="v">cd</p><p>ef</p></root>`, flatXML(d, "f"))
			require.NoError(t, d.Redo())
			assert.Equal(t, `<root><p>abycd</p><p>ef</p></root>`, flatXML(d, "f"))
		})
	})

	t.Run("a remote style on a split piece", func(t *testing.T) {
		withFlatViewCheck(t, func() {
			d1 := flatIndexDoc(t, 1, flatParas("ab", "cd", "ef"), nil)
			d2 := document.New("flat-index")
			d2.SetActor(time.ActorID{2})
			deliverEncoded(t, d1, d2)
			_ = flatXML(d2, "f")
			flatUpdate(t, d1, func(tr *json.FlatTree) {
				tr.Edit(7, 7, &json.TreeNode{Type: "text", Value: "y"}, 0)
			})
			deliverEncoded(t, d1, d2)
			_ = flatXML(d2, "f")
			flatUpdate(t, d1, func(tr *json.FlatTree) {
				tr.Style(9, 10, map[string]string{"k": "v"})
			})
			deliverEncoded(t, d1, d2)
			assert.Equal(t, `<root><p>ab</p><p>cdy</p><p k="v">ef</p></root>`, flatXML(d2, "f"))
			assert.Equal(t, flatXML(d1, "f"), flatXML(d2, "f"))
		})
	})
}

// blockRules is a view schema whose root takes blocks only: text typed at
// the root is in a virtual paragraph, which a style makes real by
// deepening what it holds.
var blockRules = []json.FlatTreeRule{
	{NodeType: "root", Content: "block*"},
	{NodeType: "p", Content: "text*", Group: "block"},
	{NodeType: "ul", Content: "li+", Group: "block"},
	{NodeType: "li", Content: "(p | ul)+"},
}

// TestFlatIndexDeepening checks the block index where deepening markers
// span blocks: a block keeps the extents open at its start, and a change
// that puts in a deepening marker rebuilds the blocks its extent spans.
func TestFlatIndexDeepening(t *testing.T) {
	t.Run("a virtual paragraph made real, split and merged", func(t *testing.T) {
		withFlatViewCheck(t, func() {
			init := json.TreeNode{Type: "root", Children: []json.TreeNode{
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "ab"}}},
				{Type: "text", Value: "wxyz"},
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "cd"}}},
			}}
			d := flatIndexDoc(t, 1, init, blockRules)
			flatUpdate(t, d, func(tr *json.FlatTree) { tr.Style(4, 5, map[string]string{"k": "v"}) })
			assert.Equal(t, `<root><p>ab</p><p k="v">wxyz</p><p>cd</p></root>`, flatXML(d, "f"))
			// Enter inside it: the copy starts a block in the extent
			flatUpdate(t, d, func(tr *json.FlatTree) { tr.Edit(7, 7, nil, 1) })
			flatUpdate(t, d, func(tr *json.FlatTree) {
				tr.Edit(9, 9, &json.TreeNode{Type: "text", Value: "q"}, 0)
			})
			assert.Equal(t, `<root><p>ab</p><p k="v">wx</p><p k="v">qyz</p><p>cd</p></root>`, flatXML(d, "f"))
			// Backspace at the start of the copy, and undo it all
			flatUpdate(t, d, func(tr *json.FlatTree) { tr.Edit(7, 9, nil, 0) })
			assert.Equal(t, `<root><p>ab</p><p k="v">wxqyz</p><p>cd</p></root>`, flatXML(d, "f"))
			for range 3 {
				require.NoError(t, d.Undo())
				tr := d.Root().GetFlatTree("f")
				require.Equal(t, tr.FlatView(tr.RootType()).ToXML(), tr.ToXML())
			}
		})
	})

	t.Run("made real concurrently with an Enter inside", func(t *testing.T) {
		withFlatViewCheck(t, func() {
			init := json.TreeNode{Type: "root", Children: []json.TreeNode{
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "ab"}}},
				{Type: "text", Value: "wxyz"},
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "cd"}}},
			}}
			d1 := flatIndexDoc(t, 1, init, blockRules)
			d2 := document.New("flat-index")
			d2.SetActor(time.ActorID{2})
			deliverEncoded(t, d1, d2)
			_ = flatXML(d2, "f")
			// d1 makes the virtual paragraph real; d2 splits it and types
			flatUpdate(t, d1, func(tr *json.FlatTree) { tr.Style(4, 5, map[string]string{"k": "v"}) })
			require.NoError(t, d2.Update(func(r *json.Object, _ *presence.Presence) error {
				r.GetFlatTree("f").Edit(6, 6, nil, 1)
				r.GetFlatTree("f").Edit(8, 8, &json.TreeNode{Type: "text", Value: "q"}, 0)
				return nil
			}))
			_ = flatXML(d2, "f")
			deliverEncoded(t, d1, d2)
			deliverEncoded(t, d2, d1)
			assert.Equal(t, flatXML(d1, "f"), flatXML(d2, "f"))
			for _, d := range []*document.Document{d1, d2} {
				tr := d.Root().GetFlatTree("f")
				assert.Equal(t, tr.FlatView(tr.RootType()).ToXML(), tr.ToXML())
			}
		})
	})

	t.Run("made real twice, split inside", func(t *testing.T) {
		withFlatViewCheck(t, func() {
			init := json.TreeNode{Type: "root", Children: []json.TreeNode{
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "ab"}}},
				{Type: "text", Value: "abcdefghijkl"},
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "cd"}}},
			}}
			d1 := flatIndexDoc(t, 1, init, blockRules)
			d2 := document.New("flat-index")
			d2.SetActor(time.ActorID{2})
			deliverEncoded(t, d1, d2)
			// both make the virtual paragraph real (one identity) by
			// splitting it, d1 once near its start, d2 three times: each of
			// d2's copies starts a block inside both extents, which only the
			// extent d1's marker brings reaches
			flatUpdate(t, d1, func(tr *json.FlatTree) { tr.Edit(6, 6, nil, 1) })
			for _, at := range []int{13, 10, 7} {
				flatUpdate(t, d2, func(tr *json.FlatTree) { tr.Edit(at, at, nil, 1) })
			}
			deliverEncoded(t, d1, d2)
			deliverEncoded(t, d2, d1)
			assert.Equal(t, flatXML(d1, "f"), flatXML(d2, "f"))
			for _, d := range []*document.Document{d1, d2} {
				tr := d.Root().GetFlatTree("f")
				assert.Equal(t, tr.FlatView(tr.RootType()).ToXML(), tr.ToXML())
			}
		})
	})

	t.Run("list items made real", func(t *testing.T) {
		withFlatViewCheck(t, func() {
			const items = 12
			ul := json.TreeNode{Type: "ul"}
			for range items {
				ul.Children = append(ul.Children, json.TreeNode{Type: "p",
					Children: []json.TreeNode{{Type: "text", Value: "abcd"}}})
			}
			init := json.TreeNode{Type: "root", Children: []json.TreeNode{
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "top"}}},
				ul,
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "end"}}},
			}}
			d := flatIndexDoc(t, 1, init, blockRules)
			// <p>top</p> is 5; per item: <li>(virtual) <p> abcd </p> </li> = 8
			item := func(k int) int { return 5 + 1 + 8*k }
			for k := range items {
				flatUpdate(t, d, func(tr *json.FlatTree) {
					tr.Style(item(k), item(k)+1, map[string]string{"k": "v"})
				})
			}
			flatUpdate(t, d, func(tr *json.FlatTree) { tr.Edit(item(5)+4, item(5)+4, nil, 2) })
			flatUpdate(t, d, func(tr *json.FlatTree) {
				tr.Edit(item(6)+2, item(6)+2, &json.TreeNode{Type: "text", Value: "z"}, 0)
			})
			for range 3 {
				require.NoError(t, d.Undo())
				tr := d.Root().GetFlatTree("f")
				require.Equal(t, tr.FlatView(tr.RootType()).ToXML(), tr.ToXML())
			}
		})
	})
}

// tableRules is a view schema with tables of rows of cells of paragraphs.
var tableRules = []json.FlatTreeRule{
	{NodeType: "root", Content: "block*"},
	{NodeType: "p", Content: "text*", Group: "block"},
	{NodeType: "table", Content: "tr+", Group: "block", TableRole: crdt.FlatTableRoleTable},
	{NodeType: "tr", Content: "td+", TableRole: crdt.FlatTableRoleRow},
	{NodeType: "td", Content: "p+", TableRole: crdt.FlatTableRoleCell},
}

// TestFlatIndexTableRows checks that a change inside a table rebuilds the
// rows it is in, and gives the table back whole where its rows do not do.
func TestFlatIndexTableRows(t *testing.T) {
	const rows, cols = 6, 3
	table := json.TreeNode{Type: "table"}
	for range rows {
		tr := json.TreeNode{Type: "tr"}
		for range cols {
			tr.Children = append(tr.Children, json.TreeNode{Type: "td", Children: []json.TreeNode{{Type: "p",
				Children: []json.TreeNode{{Type: "text", Value: "ab"}}}}})
		}
		table.Children = append(table.Children, tr)
	}
	para := json.TreeNode{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "xy"}}}
	init := json.TreeNode{Type: "root", Children: []json.TreeNode{para, table, para}}
	// <p>xy</p> is 4; a cell <td><p>ab</p></td> 6, a row <tr> 3 cells </tr> 20
	cell := func(r, c int) int { return 4 + 1 + 20*r + 1 + 6*c + 2 }

	withFlatViewCheck(t, func() {
		d1 := flatIndexDoc(t, 1, init, tableRules)
		d2 := document.New("flat-index")
		d2.SetActor(time.ActorID{2})
		deliverEncoded(t, d1, d2)
		_ = flatXML(d2, "f")

		flatUpdate(t, d1, func(tr *json.FlatTree) {
			tr.Edit(cell(2, 1)+1, cell(2, 1)+1, &json.TreeNode{Type: "text", Value: "k"}, 0)
		})
		flatUpdate(t, d1, func(tr *json.FlatTree) { tr.Edit(cell(3, 0)+1, cell(3, 0)+1, nil, 1) })
		flatUpdate(t, d2, func(tr *json.FlatTree) {
			tr.Edit(cell(4, 2), cell(4, 2)+2, nil, 0)
		})
		// a row put in after the second
		flatUpdate(t, d2, func(tr *json.FlatTree) {
			tr.Edit(4+1+20*2, 4+1+20*2, &json.TreeNode{Type: "tr", Children: []json.TreeNode{
				{Type: "td", Children: []json.TreeNode{{Type: "p"}}},
			}}, 0)
		})
		deliverEncoded(t, d1, d2)
		deliverEncoded(t, d2, d1)
		assert.Equal(t, flatXML(d1, "f"), flatXML(d2, "f"))
		// across two rows, and the undos
		flatUpdate(t, d1, func(tr *json.FlatTree) { tr.Edit(cell(0, 2)+1, cell(1, 0)+1, nil, 0) })
		for range 3 {
			require.NoError(t, d1.Undo())
			tr := d1.Root().GetFlatTree("f")
			require.Equal(t, tr.FlatView(tr.RootType()).ToXML(), tr.ToXML())
		}
		// a cell put in the first row: a new column, the whole table
		flatUpdate(t, d1, func(tr *json.FlatTree) {
			tr.Edit(4+2, 4+2, &json.TreeNode{Type: "td", Children: []json.TreeNode{{Type: "p"}}}, 0)
		})
		st := crdt.FlatIndexStats()
		assert.Positive(t, st.Rows, "rows rebuilt alone: %+v", st)
		assert.Positive(t, st.RowBail["columns"], "a new column rebuilds the table: %+v", st)
	})
}

// TestFlatIndexPatchText checks the fast path of a characters-only edit
// inside one text node: the node is copied with the change, and the view
// is the one a rebuild gives.
func TestFlatIndexPatchText(t *testing.T) {
	withFlatViewCheck(t, func() {
		d1 := flatIndexDoc(t, 1, flatParas("abcdefgh", "ijklmnop", "qrstuvwx"), nil)
		d2 := document.New("flat-index")
		d2.SetActor(time.ActorID{2})
		deliverEncoded(t, d1, d2)
		_ = flatXML(d2, "f")
		type1 := func(d *document.Document, at int, s string) {
			flatUpdate(t, d, func(tr *json.FlatTree) {
				tr.Edit(at, at, &json.TreeNode{Type: "text", Value: s}, 0)
			})
		}
		type1(d1, 13, "1")
		type1(d1, 14, "2")
		type1(d1, 3, "😀")
		flatUpdate(t, d1, func(tr *json.FlatTree) { tr.Edit(15, 17, nil, 0) })
		flatUpdate(t, d1, func(tr *json.FlatTree) {
			tr.Edit(5, 7, &json.TreeNode{Type: "text", Value: "XY"}, 0)
		})
		type1(d2, 23, "z")
		flatUpdate(t, d2, func(tr *json.FlatTree) { tr.Edit(25, 26, nil, 0) })
		deliverEncoded(t, d1, d2)
		deliverEncoded(t, d2, d1)
		assert.Equal(t, flatXML(d1, "f"), flatXML(d2, "f"))
		for range 3 {
			require.NoError(t, d1.Undo())
			tr := d1.Root().GetFlatTree("f")
			require.Equal(t, tr.FlatView(tr.RootType()).ToXML(), tr.ToXML())
		}
		st := crdt.FlatIndexStats()
		assert.Positive(t, st.FastText, "%+v", st)
	})
}
