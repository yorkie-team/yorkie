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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yorkie-team/yorkie/api/converter"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// undoneOnCollectedServer returns the text of a server that collected the first
// half of "YY" before the undo that brings it back arrived. The undo puts it
// after the "l" it was typed behind, and that "l" itself comes back after the
// second half, so the two halves are in the wrong order.
func undoneOnCollectedServer(t *testing.T) *crdt.Text {
	t.Helper()
	s := newAdvServer()
	cs := newAdvClients(t, 2)
	a, b := cs[0], cs[1]
	edit := func(c *advClient, f func(*json.Text)) {
		require.NoError(t, c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			f(r.GetText("t"))
			return nil
		}))
	}
	server, applied := document.NewInternalDocument("adv-doc"), 0
	build := func() {
		require.NoError(t, server.ApplyChangePack(change.NewPack(
			"adv-doc", change.NewCheckpoint(int64(len(s.log)), 0), advWireTrip(s.log[applied:]), nil, nil,
		), true))
		applied = len(s.log)
		_, err := server.GarbageCollect(time.MinVersionVector(server.VersionVector(), s.minVV()))
		require.NoError(t, err)
	}

	require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewText("t").Edit(0, 0, "hello")
		return nil
	}))
	require.NoError(t, s.syncAll(1, true, a, b))
	edit(b, func(text *json.Text) { text.Edit(1, 3, "") })
	edit(a, func(text *json.Text) {
		text.Edit(4, 4, "YY")
		text.Edit(4, 5, "")
		text.Edit(2, 4, "")
	})
	require.NoError(t, s.sync(a, true))
	require.NoError(t, a.doc.Undo())
	require.NoError(t, s.sync(b, true))
	s.request(b)
	build()
	require.NoError(t, s.sync(a, true))
	build()

	return server.RootObject().Get("t").(*crdt.Text)
}

// textPieces writes out every piece with the one it is linked to.
func textPieces(text *crdt.Text) string {
	var pieces []string
	for _, n := range text.Nodes() {
		link := "none"
		if id := n.InsPrevID(); id != nil {
			link = id.ToTestString()
		}
		pieces = append(pieces, fmt.Sprintf("%s %q after %s", n.ID().ToTestString(), n.Value().Value(), link))
	}
	return strings.Join(pieces, "\n")
}

// piecesInOrder returns a text that holds "XYZ" split into its characters, in
// the given order.
func piecesInOrder(order ...int) *crdt.Text {
	at := time.NewTicket(1, 1, time.InitialActorID)
	nodes := map[int]*crdt.RGATreeSplitNode[*crdt.TextValue]{}
	for i, c := range "XYZ" {
		nodes[i] = crdt.NewRGATreeSplitNode(
			crdt.NewRGATreeSplitNodeID(at, i), crdt.NewTextValue(string(c), crdt.NewRHT()),
		)
	}
	split := crdt.NewRGATreeSplit(crdt.InitialTextNode())
	prev := split.InitialHead()
	for _, i := range order {
		prev = split.InsertAfter(prev, nodes[i])
	}
	nodes[1].SetInsPrev(nodes[0])
	nodes[2].SetInsPrev(nodes[1])
	return crdt.NewText(split, time.NewTicket(1, 0, time.InitialActorID))
}

// TestTextSplitLinksOutOfOrder: a piece can stand before the one it was split
// from. A copy and a snapshot of such a text used to fail, or to link the piece
// to another one, because they looked for the link among the pieces read so far.
func TestTextSplitLinksOutOfOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		text func() *crdt.Text
	}{
		{"after an undo", func() *crdt.Text { return undoneOnCollectedServer(t) }},
		{"no earlier piece before it", func() *crdt.Text { return piecesInOrder(1, 2, 0) }},
		{"another earlier piece before it", func() *crdt.Text { return piecesInOrder(0, 2, 1) }},
		{"in order", func() *crdt.Text { return piecesInOrder(0, 1, 2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := tc.text()
			copied, err := text.DeepCopy()
			require.NoError(t, err)

			root := crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket)
			root.Set("t", text)
			bytes, err := converter.SnapshotToBytes(root, nil)
			require.NoError(t, err)
			loadedRoot, _, err := converter.BytesToSnapshot(bytes)
			require.NoError(t, err)
			loaded := loadedRoot.Get("t").(*crdt.Text)

			require.Equal(t, textPieces(text), textPieces(copied.(*crdt.Text)))
			require.Equal(t, textPieces(text), textPieces(loaded))

			// Type at the end of every piece. This follows the link.
			at := int64(100)
			for _, n := range text.Nodes() {
				pos := crdt.NewRGATreeSplitNodePos(n.ID(), len(n.Value().Value()))
				at++
				for _, x := range []*crdt.Text{text, copied.(*crdt.Text), loaded} {
					_, _, _, _, _, err := x.Edit(pos, pos, "!", nil, time.NewTicket(at, 1, time.InitialActorID), nil)
					require.NoError(t, err)
				}
			}
			require.Equal(t, textPieces(text), textPieces(copied.(*crdt.Text)))
			require.Equal(t, textPieces(text), textPieces(loaded))
		})
	}
}

// TestTextSplitLinksForOlderReaders: a reader before this change looks a link up
// among the pieces it has read and fails if it is not there. The writer leaves
// out such a link, and no other.
func TestTextSplitLinksForOlderReaders(t *testing.T) {
	for _, tc := range []struct {
		order []int
		links map[int32]int32 // offset of a piece -> offset of its link
	}{
		{[]int{0, 1, 2}, map[int32]int32{1: 0, 2: 1}},
		{[]int{1, 2, 0}, map[int32]int32{2: 1}},
		{[]int{0, 2, 1}, map[int32]int32{1: 0}},
		{[]int{2, 1, 0}, map[int32]int32{}},
	} {
		root := crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket)
		root.Set("t", piecesInOrder(tc.order...))
		bytes, err := converter.SnapshotToBytes(root, nil)
		require.NoError(t, err)
		snapshot := &api.Snapshot{}
		require.NoError(t, proto.Unmarshal(bytes, snapshot))

		links := map[int32]int32{}
		for _, n := range snapshot.Root.GetJsonObject().Nodes[0].Element.GetText().Nodes {
			if n.InsPrevId != nil {
				links[n.Id.Offset] = n.InsPrevId.Offset
			}
		}
		require.Equal(t, tc.links, links, "order %v", tc.order)
	}
}
