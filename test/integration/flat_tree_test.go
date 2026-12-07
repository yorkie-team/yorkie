//go:build integration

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

package integration

import (
	"context"
	"fmt"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/client"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/test/helper"
)

// flatParas is a root of paragraphs holding the given texts.
func flatParas(texts ...string) json.TreeNode {
	root := json.TreeNode{Type: "doc"}
	for _, s := range texts {
		p := json.TreeNode{Type: "p"}
		if s != "" {
			p.Children = []json.TreeNode{{Type: "text", Value: s}}
		}
		root.Children = append(root.Children, p)
	}
	return root
}

// flatXML returns the XML of the FlatTree at key "f" of the document.
func flatXML(d *document.Document) string {
	return d.Root().GetFlatTree("f").ToXML()
}

// assertFlatConverged syncs the clients and checks their documents and
// FlatTrees are equal.
func assertFlatConverged(t *testing.T, pairs ...clientAndDocPair) {
	syncClientsThenAssertEqual(t, pairs)
	for _, p := range pairs[1:] {
		assert.Equal(t, flatXML(pairs[0].doc), flatXML(p.doc))
	}
}

// updateFlat applies fn to the FlatTree of the document in one change.
func updateFlat(t *testing.T, d *document.Document, fn func(f *json.FlatTree)) {
	assert.NoError(t, d.Update(func(r *json.Object, p *presence.Presence) error {
		fn(r.GetFlatTree("f"))
		return nil
	}))
}

// attachFlat attaches a document holding a FlatTree of root to c1 and the
// same document to c2, synced on both.
func attachFlat(
	t *testing.T,
	c1, c2 *client.Client,
	root json.TreeNode,
	rules []json.FlatTreeRule,
) (*document.Document, *document.Document) {
	ctx := context.Background()
	d1 := document.New(helper.TestKey(t))
	assert.NoError(t, c1.Attach(ctx, d1))
	assert.NoError(t, d1.Update(func(r *json.Object, p *presence.Presence) error {
		r.SetNewFlatTreeWithOptions("f", root, json.FlatTreeOptions{Rules: rules})
		return nil
	}))
	assert.NoError(t, c1.Sync(ctx))
	d2 := document.New(helper.TestKey(t))
	assert.NoError(t, c2.Attach(ctx, d2))
	assert.Equal(t, flatXML(d1), flatXML(d2))
	return d1, d2
}

func TestFlatTree(t *testing.T) {
	clients := activeClients(t, 2)
	c1, c2 := clients[0], clients[1]
	defer deactivateAndCloseClients(t, clients)

	t.Run("concurrent typing and enter converge test", func(t *testing.T) {
		ctx := context.Background()
		d1, d2 := attachFlat(t, c1, c2, flatParas("abcd"), nil)

		updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(2, 2, &json.TreeNode{Type: "text", Value: "X"}, 0) })
		updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(3, 3, nil, 1) })
		updateFlat(t, d2, func(f *json.FlatTree) { f.Edit(3, 3, nil, 1) })
		updateFlat(t, d2, func(f *json.FlatTree) { f.Edit(2, 2, &json.TreeNode{Type: "text", Value: "Y"}, 0) })
		assertFlatConverged(t, clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2})

		assert.NoError(t, c1.Detach(ctx, d1))
		assert.NoError(t, c2.Detach(ctx, d2))
	})

	t.Run("cross-paragraph delete, style, merge and undo converge test", func(t *testing.T) {
		ctx := context.Background()
		d1, d2 := attachFlat(t, c1, c2, flatParas("ab", "cd", "ef"), nil)

		// <doc><p>ab</p><p>cd</p><p>ef</p></doc>
		updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(2, 10, nil, 0) })
		updateFlat(t, d2, func(f *json.FlatTree) { f.Edit(5, 5, &json.TreeNode{Type: "text", Value: "X"}, 0) })
		updateFlat(t, d2, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"bold": "true"}) })
		assertFlatConverged(t, clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2})

		// undo the delete on d1 while d2 merges what is left
		assert.NoError(t, d1.Undo())
		updateFlat(t, d2, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"k": "v"}) })
		assertFlatConverged(t, clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2})
		assert.NoError(t, d1.Redo())
		assertFlatConverged(t, clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2})

		assert.NoError(t, c1.Detach(ctx, d1))
		assert.NoError(t, c2.Detach(ctx, d2))
	})

	t.Run("rules reach the other client test", func(t *testing.T) {
		ctx := context.Background()
		rules := []json.FlatTreeRule{
			{NodeType: "ul", Content: "li+"},
			{NodeType: "li", Content: "(p | ul)+"},
		}
		root := json.TreeNode{Type: "root", Children: []json.TreeNode{
			{Type: "ul", Children: []json.TreeNode{
				{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "x"}}},
			}},
			{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "y"}}},
		}}
		d1, d2 := attachFlat(t, c1, c2, root, rules)
		want := "<root><ul><li><p>x</p></li></ul><p>y</p></root>"
		assert.Equal(t, want, flatXML(d1))
		assert.Equal(t, want, flatXML(d2))
		assert.Equal(t, rules, d2.Root().GetFlatTree("f").Rules())

		updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(4, 4, &json.TreeNode{Type: "text", Value: "A"}, 0) })
		updateFlat(t, d2, func(f *json.FlatTree) { f.Edit(4, 4, nil, 1) })
		assertFlatConverged(t, clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2})

		assert.NoError(t, c1.Detach(ctx, d1))
		assert.NoError(t, c2.Detach(ctx, d2))
	})

	t.Run("flat tree edited before attach keeps converging test", func(t *testing.T) {
		ctx := context.Background()
		d1 := document.New(helper.TestKey(t))
		assert.NoError(t, d1.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetNewFlatTree("f", flatParas("ab"))
			return nil
		}))
		updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(2, 2, &json.TreeNode{Type: "text", Value: "X"}, 0) })
		updateFlat(t, d1, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"a": "1"}) })
		assert.NoError(t, c1.Attach(ctx, d1))

		updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(1, 1, &json.TreeNode{Type: "text", Value: "Q"}, 0) })
		updateFlat(t, d1, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"b": "2"}) })
		assert.NoError(t, c1.Sync(ctx))
		d2 := document.New(helper.TestKey(t))
		assert.NoError(t, c2.Attach(ctx, d2))
		updateFlat(t, d2, func(f *json.FlatTree) { f.Edit(5, 5, &json.TreeNode{Type: "text", Value: "Z"}, 0) })
		updateFlat(t, d1, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"c": "3"}) })
		assertFlatConverged(t, clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2})
		assert.Equal(t, `<doc><p a="1" b="2" c="3">QaXbZ</p></doc>`, flatXML(d1))

		assert.NoError(t, c1.Detach(ctx, d1))
		assert.NoError(t, c2.Detach(ctx, d2))
	})

	t.Run("tree and flat tree in one document test", func(t *testing.T) {
		ctx := context.Background()
		d1 := document.New(helper.TestKey(t))
		assert.NoError(t, c1.Attach(ctx, d1))
		d2 := document.New(helper.TestKey(t))
		assert.NoError(t, c2.Attach(ctx, d2))

		assert.NoError(t, d1.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetNewTree("t", flatParas("ab", "cd"))
			r.SetNewFlatTree("f", flatParas("ab", "cd"))
			return nil
		}))
		assert.NoError(t, c1.Sync(ctx))
		assert.NoError(t, c2.Sync(ctx))

		assert.NoError(t, d1.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetTree("t").Edit(1, 1, &json.TreeNode{Type: "text", Value: "X"}, 0)
			r.GetFlatTree("f").Edit(1, 1, &json.TreeNode{Type: "text", Value: "X"}, 0)
			return nil
		}))
		assert.NoError(t, d2.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetTree("t").Edit(5, 5, &json.TreeNode{Type: "text", Value: "Y"}, 0)
			r.GetFlatTree("f").Edit(5, 5, &json.TreeNode{Type: "text", Value: "Y"}, 0)
			r.GetTree("t").Style(0, 1, map[string]string{"a": "b"})
			r.GetFlatTree("f").Style(0, 1, map[string]string{"a": "b"})
			return nil
		}))
		assertFlatConverged(t, clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2})
		assert.Equal(t, d1.Root().GetTree("t").ToXML(), flatXML(d1))
		assert.Equal(t, `<doc><p a="b">Xab</p><p>Ycd</p></doc>`, flatXML(d1))

		assert.NoError(t, c1.Detach(ctx, d1))
		assert.NoError(t, c2.Detach(ctx, d2))
	})
}

func TestFlatTreeSnapshot(t *testing.T) {
	clients := activeClients(t, 3)
	c1, c2, c3 := clients[0], clients[1], clients[2]
	defer deactivateAndCloseClients(t, clients)

	t.Run("new client attaches from a snapshot and keeps editing test", func(t *testing.T) {
		ctx := context.Background()
		d1, d2 := attachFlat(t, c1, c2, flatParas(""), []json.FlatTreeRule{
			{NodeType: "doc", Content: "p*"},
			{NodeType: "p", Content: "text*"},
		})

		// more changes than the snapshot threshold
		for i := 0; i < int(helper.SnapshotThreshold)*3; i++ {
			updateFlat(t, d1, func(f *json.FlatTree) {
				at := f.Len() - 1
				if i%7 == 6 {
					f.Edit(at, at, nil, 1)
				} else {
					f.Edit(at, at, &json.TreeNode{Type: "text", Value: fmt.Sprintf("%d", i%10)}, 0)
				}
			})
		}
		updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(3, 8, nil, 0) })
		updateFlat(t, d1, func(f *json.FlatTree) { f.Style(0, 1, map[string]string{"k": "v"}) })
		assertFlatConverged(t, clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2})

		// the server stores a snapshot of the document (in the background,
		// so wait for it)
		be := defaultServer.Backend()
		project, err := defaultServer.DefaultProject(ctx)
		assert.NoError(t, err)
		docInfo, err := be.DB.FindDocInfoByKey(ctx, project.ID, d1.Key())
		assert.NoError(t, err)
		assert.Eventually(t, func() bool {
			snap, err := be.DB.FindClosestSnapshotInfo(
				ctx,
				types.DocRefKey{ProjectID: project.ID, DocID: docInfo.ID},
				docInfo.ServerSeq,
				false,
			)
			return err == nil && snap.ServerSeq > 0
		}, 5*gotime.Second, 50*gotime.Millisecond)

		// a new client attaches and gets the same tree
		d3 := document.New(d1.Key())
		assert.NoError(t, c3.Attach(ctx, d3))
		assert.Equal(t, flatXML(d1), flatXML(d3))
		assert.Equal(t, d1.Marshal(), d3.Marshal())
		assert.Equal(t, d1.Root().GetFlatTree("f").Rules(), d3.Root().GetFlatTree("f").Rules())

		// all three edit at once and converge
		updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(1, 1, &json.TreeNode{Type: "text", Value: "A"}, 0) })
		updateFlat(t, d2, func(f *json.FlatTree) { f.Edit(2, 2, nil, 1) })
		updateFlat(t, d3, func(f *json.FlatTree) { f.Edit(1, 3, &json.TreeNode{Type: "text", Value: "C"}, 0) })
		assertFlatConverged(t,
			clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2}, clientAndDocPair{c3, d3})

		// once every client knows the removals, all of them collect them
		assertFlatConverged(t,
			clientAndDocPair{c1, d1}, clientAndDocPair{c2, d2}, clientAndDocPair{c3, d3})
		for _, d := range []*document.Document{d1, d2, d3} {
			assert.Equal(t, 0, d.GarbageLen())
			assert.Equal(t, d1.DocSize(), d.DocSize())
		}

		assert.NoError(t, c1.Detach(ctx, d1))
		assert.NoError(t, c2.Detach(ctx, d2))
		assert.NoError(t, c3.Detach(ctx, d3))
	})
}

// forgeRestoreSpans applies forge to every FlatTree restore span the
// changes carry and returns how many it saw.
func forgeRestoreSpans(changes []*change.Change, forge func(*crdt.FlatRestoreSpan)) int {
	forged := 0
	for _, c := range changes {
		for _, op := range c.Operations() {
			edit, ok := op.(*operations.FlatTreeEdit)
			if !ok {
				continue
			}
			for _, span := range edit.RestoreSpans() {
				forge(span)
				forged++
			}
		}
	}
	return forged
}

// TestFlatTreeForgedRestore pins that a stored restore no honest undo sends
// (a marker where a character was, a range past the end of the run), which
// the push path cannot check without the document, stops neither the server
// rebuilding a document that holds the run as a ghost, nor the pull that
// builds it, nor a client attaching from a snapshot that holds the
// tombstone: the edit is a no-op wherever it replays.
func TestFlatTreeForgedRestore(t *testing.T) {
	clients := activeClients(t, 3)
	c1, c2, c3 := clients[0], clients[1], clients[2]
	defer deactivateAndCloseClients(t, clients)

	for name, forge := range map[string]func(*crdt.FlatRestoreSpan){
		"a marker where a character was": func(span *crdt.FlatRestoreSpan) {
			span.Value.Tokens[1] = crdt.FlatToken{Marker: crdt.NewFlatMarker("p", crdt.IntLevel(0))}
		},
		"a range past the end of the run": func(span *crdt.FlatRestoreSpan) {
			span.End += 2
			span.Value.Tokens = append(span.Value.Tokens, crdt.FlatToken{Char: 'y'}, crdt.FlatToken{Char: 'z'})
		},
	} {
		t.Run(name, func(t *testing.T) {
			testForgedRestore(t, c1, c2, c3, forge)
		})
	}
}

func testForgedRestore(t *testing.T, c1, c2, c3 *client.Client, forge func(*crdt.FlatRestoreSpan)) {
	ctx := context.Background()
	d1, d2 := attachFlat(t, c1, c2, flatParas("abcd"), nil)
	assert.NoError(t, d1.ClearHistory())
	updateFlat(t, d1, func(f *json.FlatTree) { f.Edit(2, 4, nil, 0) })
	require.NoError(t, c1.Sync(ctx))
	require.NoError(t, c2.Sync(ctx))

	// changes from d2, more than a snapshot's threshold, after which the
	// document the server builds holds the removed run as a ghost (its stored
	// snapshots keep the tombstone); d1 does not pull them, as a snapshot
	// would clear its history
	be := defaultServer.Backend()
	project, err := defaultServer.DefaultProject(ctx)
	require.NoError(t, err)
	for i := 0; i < int(helper.SnapshotThreshold)*2; i++ {
		assert.NoError(t, d2.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetInteger("n", i)
			return nil
		}))
	}
	require.NoError(t, c2.Sync(ctx))
	hasGhost := func(root *crdt.Object) bool {
		for _, node := range root.Get("f").(*crdt.FlatTree).Nodes() {
			if node.Value().Ghost {
				return true
			}
		}
		return false
	}
	docInfo, err := be.DB.FindDocInfoByKey(ctx, project.ID, d1.Key())
	require.NoError(t, err)
	built, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	require.True(t, hasGhost(built.RootObject()), "the server's document collects the run")

	// the undo, forged on its way out; the push stores it
	require.NoError(t, d1.Undo())
	require.Equal(t, 1, forgeRestoreSpans(d1.CreateChangePack().Changes, forge))
	require.NoError(t, c1.Sync(ctx))

	// the server rebuilds the document past it
	docInfo, err = be.DB.FindDocInfoByKey(ctx, project.ID, d1.Key())
	require.NoError(t, err)
	built, err = packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	assert.Equal(t, "<doc><p>ad</p></doc>", built.RootObject().Get("f").(*crdt.FlatTree).ToXML())

	// and so do a client attaching from the snapshot and one that holds the
	// document
	d3 := document.New(d1.Key())
	require.NoError(t, c3.Attach(ctx, d3))
	assert.Equal(t, "<doc><p>ad</p></doc>", flatXML(d3))
	require.NoError(t, c2.Sync(ctx))
	assert.Equal(t, "<doc><p>ad</p></doc>", flatXML(d2))

	assert.NoError(t, c1.Detach(ctx, d1))
	assert.NoError(t, c2.Detach(ctx, d2))
	assert.NoError(t, c3.Detach(ctx, d3))
}
