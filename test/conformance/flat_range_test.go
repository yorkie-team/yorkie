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

package conformance

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"

	"github.com/yorkie-team/yorkie/api/converter"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// Range style writes (pending_ranges): a style on an element is a range from
// its marker to the last token its author saw, so a marker someone split off
// concurrently gets it too. The write stays on the marker until every replica
// knows it; GC drops it then. These tests drive the replicas by hand to put
// the GC and the arrivals exactly where each case needs them.

// rangeRun starts n flat replicas of root.
func rangeRun(t *testing.T, n int, root *json.TreeNode) *rangeReplicas {
	t.Helper()
	flatEngine, crdt.FlatTestSchema = true, spaceSchema()
	t.Cleanup(func() { flatEngine, crdt.FlatTestSchema = false, nil })
	rn := &run{minVVMode: true, snapshotOK: true}
	rn.setup(n, Init{Node: root})
	return &rangeReplicas{t: t, rn: rn}
}

type rangeReplicas struct {
	t  *testing.T
	rn *run
}

// do runs an op on replica r and returns its changes (not yet delivered).
func (x *rangeReplicas) do(r int, st Step) []*change.Change {
	x.rn.update(r, func(t treeEditor) { treeOp(t, st) })
	return x.rn.take(r)
}

// deliver applies changes to replica r without collecting garbage.
func (x *rangeReplicas) deliver(r int, changes []*change.Change) {
	x.rn.apply(r, changes, change.NewCheckpoint(0, 0), time.InitialVersionVector)
	x.rn.rows[r] = x.rn.docs[r].VersionVector()
}

// gc collects on replica r what every replica knows (minVV of all rows).
func (x *rangeReplicas) gc(r int) {
	x.rn.apply(r, nil, change.NewCheckpoint(0, 0), x.rn.minVV())
}

// gcAll collects on every replica.
func (x *rangeReplicas) gcAll() {
	for r := range x.rn.docs {
		x.gc(r)
	}
}

// pending counts the range writes replica r still keeps.
func (x *rangeReplicas) pending(r int) int {
	ft := x.rn.docs[r].RootObject().Get("t").(*crdt.FlatTree)
	n := 0
	for _, pair := range ft.GCPairs() {
		if _, ok := pair.Child.(*crdt.FlatStyleRegion); ok {
			n++
		}
	}
	return n
}

// snapshotHasRange tells whether replica r's snapshot still carries a
// pending range write: a marker of the tree with pending_ranges.
func (x *rangeReplicas) snapshotHasRange(r int) bool {
	b, err := converter.SnapshotToBytes(x.rn.docs[r].RootObject(), nil)
	assert.NoError(x.t, err)
	snapshot := &api.Snapshot{}
	assert.NoError(x.t, proto.Unmarshal(b, snapshot))
	for _, member := range snapshot.GetRoot().GetJsonObject().GetNodes() {
		for _, node := range member.GetElement().GetFlatTree().GetNodes() {
			for _, tok := range node.GetValue().GetTokens() {
				if len(tok.GetMarker().GetPendingRanges()) > 0 {
					return true
				}
			}
		}
	}
	return false
}

// assertAll checks every replica shows want and survives a snapshot rebuild.
func (x *rangeReplicas) assertAll(want string) {
	x.t.Helper()
	for r, d := range x.rn.docs {
		assert.Equal(x.t, want, treeXML(d), "d%d", r+1)
		rebuilt, ok := x.rn.snapshotMatches(r)
		assert.True(x.t, ok, "d%d snapshot rebuild", r+1)
		if rebuilt != nil {
			assert.Equal(x.t, want, treeXML(rebuilt), "d%d rebuilt", r+1)
		}
	}
}

func paras(texts ...string) *json.TreeNode {
	root := &json.TreeNode{Type: "root"}
	for _, s := range texts {
		root.Children = append(root.Children, json.TreeNode{
			Type: "p", Children: []json.TreeNode{{Type: textType, Value: s}},
		})
	}
	return root
}

var styleK = Step{Op: opStyle, From: 0, To: 1, Attrs: map[string]string{"k": "v"}}

// 1. Once every replica knows the write, GC drops it: no register on the
// marker, none in the snapshot, and the style itself stays.
func TestFlatRangeGCDropsWrite(t *testing.T) {
	x := rangeRun(t, 2, paras("abc", "def"))
	ch := x.do(0, styleK)
	assert.Equal(t, 1, x.pending(0), "the author keeps the write")
	x.deliver(1, ch)
	assert.Equal(t, 1, x.pending(1), "the receiver keeps it too until all know it")
	assert.True(t, x.snapshotHasRange(1), "before GC the snapshot carries it")

	x.gcAll()
	for r := range 2 {
		assert.Equal(t, 0, x.pending(r), "d%d after GC", r+1)
		assert.False(t, x.snapshotHasRange(r), "d%d snapshot after GC", r+1)
	}
	x.assertAll(`<root><p k="v">abc</p><p>def</p></root>`)
}

// 2. A split made concurrently and arriving after the style (but before GC)
// gets the style on the part it split off.
func TestFlatRangeSplitArrivesBeforeGC(t *testing.T) {
	x := rangeRun(t, 3, paras("abc", "def"))
	style := x.do(0, styleK)
	split := x.do(1, Step{Op: opEdit, From: 2, To: 2, Split: 1}) // a|bc
	x.deliver(2, style)
	x.deliver(2, split) // d3: the split arrives after the style
	x.deliver(0, split)
	x.deliver(1, style)
	x.gcAll()
	for r := range 3 {
		assert.Equal(t, 0, x.pending(r), "d%d after GC", r+1)
	}
	x.assertAll(`<root><p k="v">a</p><p k="v">bc</p><p>def</p></root>`)
}

// 4. Cutting the paragraph and pasting it after the next one, concurrently
// with the style: the pasted copy is new tokens outside the range, so it does
// not get the style (as in the current Tree and Yjs), and the replicas agree.
func TestFlatRangeCutPaste(t *testing.T) {
	x := rangeRun(t, 2, paras("ab", "cd"))
	style := x.do(0, styleK)
	x.rn.update(1, func(tr treeEditor) {
		tr.Edit(0, 4, nil, 0) // cut <p>ab</p>
		tr.Edit(4, 4, &json.TreeNode{Type: "p", Children: []json.TreeNode{{Type: textType, Value: "ab"}}}, 0)
	})
	move := x.rn.take(1)
	x.deliver(0, move)
	x.deliver(1, style)
	x.gcAll()
	for r := range 2 {
		assert.Equal(t, 0, x.pending(r), "d%d after GC", r+1)
	}
	x.assertAll(`<root><p>cd</p><p>ab</p></root>`)
}

// 5. Wrapping the paragraph into a list concurrently with the style: the
// wrapped copy sits at another level, so the range does not reach it; the
// replicas agree and GC drops the write.
func TestFlatRangeWrapIntoList(t *testing.T) {
	x := rangeRun(t, 2, paras("ab", "cd"))
	style := x.do(0, styleK)
	x.rn.update(1, func(tr treeEditor) {
		tr.Edit(0, 4, &json.TreeNode{Type: "ul", Children: []json.TreeNode{{
			Type: "li", Children: []json.TreeNode{{
				Type: "p", Children: []json.TreeNode{{Type: textType, Value: "ab"}},
			}},
		}}}, 0)
	})
	wrap := x.rn.take(1)
	x.deliver(0, wrap)
	x.deliver(1, style)
	x.gcAll()
	for r := range 2 {
		assert.Equal(t, 0, x.pending(r), "d%d after GC", r+1)
	}
	x.assertAll(`<root><ul><li><p>ab</p></li></ul><p>cd</p></root>`)
}

// 6. A snapshot taken while the write is pending carries it: the replica
// rebuilt from it still gives the style to a split that arrives later.
func TestFlatRangeSnapshotThenLateSplit(t *testing.T) {
	x := rangeRun(t, 3, paras("abc", "def"))
	style := x.do(0, styleK)
	split := x.do(1, Step{Op: opEdit, From: 2, To: 2, Split: 1})
	x.deliver(2, style)
	assert.True(t, x.snapshotHasRange(2))
	x.rn.docs[2] = x.rn.rebuild(2) // d3 restarts from its snapshot
	x.deliver(2, split)
	x.deliver(0, split)
	x.deliver(1, style)
	x.gcAll()
	x.assertAll(`<root><p k="v">a</p><p k="v">bc</p><p>def</p></root>`)
}

// 3. The last token of the range is collected while the write is pending, in
// an order the server allows (a replica collects only once it holds every
// change on the server). d3 has seen the removal of c but
// not the style; d2 holds everything and collects c; then d3 splits the
// paragraph concurrently with the style. The split-off part must get the
// style, and the range must still end at c.
func TestFlatRangeLastCollectedThenSplit(t *testing.T) {
	x := rangeRun(t, 3, paras("abc", "de", "fg"))
	del := x.do(1, Step{Op: opEdit, From: 3, To: 4})             // d2 removes c
	x.deliver(2, del)                                            // d3 sees it
	style := x.do(0, styleK)                                     // d1 styles, range ends at c
	x.deliver(0, del)                                            // d1's push-pull brings the removal
	x.deliver(1, style)                                          // d2 now holds every change
	x.gc(1)                                                      // all know the removal: d2 collects c
	split := x.do(2, Step{Op: opEdit, From: 2, To: 2, Split: 1}) // d3: a|b, no style yet
	x.deliver(1, split)
	x.deliver(0, split)
	x.deliver(2, style)
	x.gcAll()
	x.assertAll(`<root><p k="v">a</p><p k="v">b</p><p>de</p><p>fg</p></root>`)
}
