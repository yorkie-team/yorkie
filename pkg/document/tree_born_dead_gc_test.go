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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/resource"
)

// updateTree runs one Update on the tree under "t".
func updateTree(t *testing.T, c *advClient, fn func(tree *json.Tree)) {
	t.Helper()
	require.NoError(t, c.doc.Update(func(root *json.Object, _ *presence.Presence) error {
		fn(root.GetTree("t"))
		return nil
	}))
}

// newBornDeadClients returns n synced clients sharing
// <r><s><p>ab</p></s><p>cd</p></r>.
func newBornDeadClients(t *testing.T, n int) (*advServer, []*advClient) {
	t.Helper()
	s, cs := newAdvServer(), newAdvClients(t, n)
	require.NoError(t, cs[0].doc.Update(func(root *json.Object, _ *presence.Presence) error {
		root.SetNewTree("t", json.TreeNode{Type: "r", Children: []json.TreeNode{
			{Type: "s", Children: []json.TreeNode{
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "ab"}}},
			}},
			{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "cd"}}},
		}})
		return nil
	}))
	require.NoError(t, s.syncAll(2, true, cs...))
	return s, cs
}

// treeRemovals maps every tree node to the ticket it was removed at.
func treeRemovals(t *testing.T, doc *document.Document) map[string]string {
	t.Helper()
	removals := map[string]string{}
	for _, node := range treeCRDT(t, doc).Nodes() {
		at := "live"
		if node.RemovedAt() != nil {
			at = node.RemovedAt().Key()
		}
		removals[node.IDString()] = at
	}
	return removals
}

// TestBornDeadTreeNodeWaitsForItsInserter is yorkie#2327: a node inserted into
// a concurrently removed parent must stay until its inserter has seen the
// removal, because until then the inserter keeps naming it.
func TestBornDeadTreeNodeWaitsForItsInserter(t *testing.T) {
	s, cs := newBornDeadClients(t, 2)
	inserter, remover := cs[0], cs[1]

	updateTree(t, remover, func(tree *json.Tree) { tree.EditByPath([]int{0}, []int{1}, nil, 0) })
	updateTree(t, inserter, func(tree *json.Tree) {
		tree.EditByPath([]int{0, 0, 2}, []int{0, 0, 2}, &json.TreeNode{Type: "text", Value: "x"}, 0)
	})
	require.NoError(t, s.sync(inserter, true))

	// The second sync reports that the remover holds "x", so the minimum
	// vector now covers the insert. The inserter has not seen the removal.
	require.NoError(t, s.sync(remover, true))
	garbage := remover.doc.GarbageLen()
	require.NoError(t, s.sync(remover, true))
	assert.Equal(t, garbage, remover.doc.GarbageLen())

	// The inserter types "y" right after "x".
	updateTree(t, inserter, func(tree *json.Tree) {
		tree.EditByPath([]int{0, 0, 3}, []int{0, 0, 3}, &json.TreeNode{Type: "text", Value: "y"}, 0)
	})
	require.NoError(t, s.syncAll(3, true, inserter, remover))

	assert.Equal(t, "<r><p>cd</p></r>", treeXML(t, remover.doc))
	assert.Equal(t, "<r><p>cd</p></r>", treeXML(t, inserter.doc))
	assert.Equal(t, 0, inserter.doc.GarbageLen())
	assert.Equal(t, 0, remover.doc.GarbageLen())
}

// TestBornDeadTreeNodeRemovalTicket checks that a node ends up removed at the
// same ticket whether its insert or the removal of its parent arrives first.
func TestBornDeadTreeNodeRemovalTicket(t *testing.T) {
	text := func(value string) *json.TreeNode { return &json.TreeNode{Type: "text", Value: value} }
	removeSection := func(tree *json.Tree) { tree.EditByPath([]int{0}, []int{1}, nil, 0) }
	removeParagraph := func(tree *json.Tree) { tree.EditByPath([]int{0, 0}, []int{0, 1}, nil, 0) }
	appendX := func(tree *json.Tree) { tree.EditByPath([]int{0, 0, 2}, []int{0, 0, 2}, text("x"), 0) }

	// edits[i] is what client i does before anyone syncs; nil does nothing.
	for _, tc := range []struct {
		name  string
		edits []func(tree *json.Tree)
	}{
		{"text in a removed parent", []func(tree *json.Tree){appendX, removeParagraph, nil}},
		{"text below a removed ancestor", []func(tree *json.Tree){appendX, removeSection, nil}},
		{"nested content with attributes", []func(tree *json.Tree){func(tree *json.Tree) {
			tree.EditByPath([]int{0, 1}, []int{0, 1}, &json.TreeNode{
				Type: "p", Attributes: map[string]string{"bold": "true"},
				Children: []json.TreeNode{{Type: "b", Children: []json.TreeNode{*text("x")}}},
			}, 0)
		}, removeSection, nil}},
		{"parent and ancestor removed apart", []func(tree *json.Tree){appendX, removeParagraph, removeSection}},
		{"ancestor and parent removed apart", []func(tree *json.Tree){appendX, removeSection, removeParagraph}},
		{"insert into an own split of the parent", []func(tree *json.Tree){func(tree *json.Tree) {
			tree.EditByPath([]int{0, 0, 1}, []int{0, 0, 1}, nil, 1)
			tree.EditByPath([]int{0, 1, 1}, []int{0, 1, 1}, text("x"), 0)
		}, removeSection, nil}},
		{"inserter deletes its own insert", []func(tree *json.Tree){func(tree *json.Tree) {
			appendX(tree)
			tree.EditByPath([]int{0, 0, 2}, []int{0, 0, 3}, nil, 0)
		}, removeSection, nil}},
	} {
		// Clients receive the changes of the others in the order they were
		// pushed in, after their own.
		for _, order := range [][]int{{0, 1, 2}, {1, 0, 2}, {2, 1, 0}} {
			t.Run(fmt.Sprintf("%s %v", tc.name, order), func(t *testing.T) {
				s, cs := newBornDeadClients(t, 3)
				for i, edit := range tc.edits {
					if edit != nil {
						updateTree(t, cs[i], edit)
					}
				}
				ordered := []*advClient{cs[order[0]], cs[order[1]], cs[order[2]]}

				require.NoError(t, s.syncAll(2, false, ordered...))
				want := treeRemovals(t, cs[0].doc)
				for _, c := range cs {
					assert.Equal(t, want, treeRemovals(t, c.doc))
					assert.Equal(t, cs[0].doc.DocSize(), c.doc.DocSize())
					assertRebuildsSame(t, c.doc, "before GC")
				}

				require.NoError(t, s.syncAll(2, true, ordered...))
				for _, c := range cs {
					assert.Equal(t, 0, c.doc.GarbageLen())
					assert.Equal(t, resource.DataSize{}, c.doc.DocSize().GC)
					assertRebuildsSame(t, c.doc, "after GC")
				}
			})
		}
	}
}

// TestBornDeadTreeNodeDeletedByAThirdClient has a client that saw the insert
// but not the removal delete the new node too. Both deletes are then
// concurrent, and every replica must keep the same one.
func TestBornDeadTreeNodeDeletedByAThirdClient(t *testing.T) {
	s, cs := newBornDeadClients(t, 3)
	inserter, remover, third := cs[0], cs[1], cs[2]

	updateTree(t, remover, func(tree *json.Tree) { tree.EditByPath([]int{0}, []int{1}, nil, 0) })
	updateTree(t, inserter, func(tree *json.Tree) {
		tree.EditByPath([]int{0, 0, 2}, []int{0, 0, 2}, &json.TreeNode{Type: "text", Value: "x"}, 0)
	})
	require.NoError(t, s.sync(inserter, true))
	require.NoError(t, s.sync(third, true))
	updateTree(t, third, func(tree *json.Tree) { tree.EditByPath([]int{0, 0, 2}, []int{0, 0, 3}, nil, 0) })

	require.NoError(t, s.syncAll(2, false, remover, third, inserter))
	assert.Equal(t, treeRemovals(t, third.doc), treeRemovals(t, inserter.doc))
	assert.Equal(t, treeRemovals(t, third.doc), treeRemovals(t, remover.doc))

	require.NoError(t, s.syncAll(2, true, cs...))
	for _, c := range cs {
		assert.Equal(t, 0, c.doc.GarbageLen())
	}
}

// TestBornDeadTreeNodeKeepsLiveSize checks that a node that was never visible
// takes nothing out of the live size.
func TestBornDeadTreeNodeKeepsLiveSize(t *testing.T) {
	s, cs := newBornDeadClients(t, 2)
	inserter, remover := cs[0], cs[1]

	updateTree(t, remover, func(tree *json.Tree) { tree.EditByPath([]int{0}, []int{1}, nil, 0) })
	updateTree(t, inserter, func(tree *json.Tree) {
		tree.EditByPath([]int{0, 0, 2}, []int{0, 0, 2}, &json.TreeNode{Type: "text", Value: "xyz"}, 0)
	})
	require.NoError(t, s.sync(inserter, false))

	live := remover.doc.DocSize().Live
	require.NoError(t, s.sync(remover, false))
	assert.Equal(t, live, remover.doc.DocSize().Live)
	assertRebuildsSame(t, remover.doc, "after the insert")
}
