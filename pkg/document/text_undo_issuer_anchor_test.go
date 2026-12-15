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
	gotime "time"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

func textEdit(t *testing.T, c *advClient, from, to int, content string) {
	t.Helper()
	require.NoError(t, c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetText("t").Edit(from, to, content)
		return nil
	}))
}

func textString(t *testing.T, c *advClient) string {
	t.Helper()
	return textOf(t, c.doc, "t").String()
}

// textPair returns two replicas that hold content and no history.
func textPair(t *testing.T, content string) (*advServer, *advClient, *advClient) {
	t.Helper()
	s := newAdvServer()
	cs := newAdvClients(t, 2)
	require.NoError(t, cs[0].doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewText("t").Edit(0, 0, content)
		return nil
	}))
	require.NoError(t, s.syncAll(2, false, cs...))
	require.NoError(t, cs[0].doc.ClearHistory())
	return s, cs[0], cs[1]
}

// pendingRestore returns the edit of the undo or redo c queued last.
func pendingRestore(t *testing.T, c *advClient) *operations.Edit {
	t.Helper()
	changes := c.doc.CreateChangePack().Changes
	require.NotEmpty(t, changes)
	ops := changes[len(changes)-1].Operations()
	require.Len(t, ops, 1)
	edit, ok := ops[0].(*operations.Edit)
	require.True(t, ok)
	require.NotEqual(t, crdt.RestoreModeNone, edit.RestoreMode())
	return edit
}

// deliverFrom applies what c has queued to peer with the last edit's from
// replaced by the end of the node `from`: the dead node right before the
// revived piece, which an unreleased form of the issuer sent there.
func deliverFrom(t *testing.T, c, peer *advClient, from *crdt.RGATreeSplitNode[*crdt.TextValue]) {
	t.Helper()
	pb, err := converter.ToChangePack(c.doc.CreateChangePack())
	require.NoError(t, err)
	edit := pb.Changes[len(pb.Changes)-1].Operations[0].GetEdit()
	require.NotNil(t, edit)
	edit.From = &api.TextNodePos{
		CreatedAt:      converter.ToTimeTicket(from.ID().CreatedAt()),
		Offset:         int32(from.ID().Offset()),
		RelativeOffset: int32(from.Value().Len()),
	}
	pack, err := converter.FromChangePack(pb)
	require.NoError(t, err)
	require.NoError(t, peer.doc.ApplyChangePack(
		change.NewPack(peer.doc.Key(), peer.doc.Checkpoint(), pack.Changes, nil, nil)))
}

// TestTextRestoreAnchorsOnLiveNode: an outgoing restore must name only nodes
// the issuer sees live. A peer may have purged the dead node right before the
// revived piece, and released JS and iOS SDKs resolve both positions of every
// remote edit and reject the change when one is gone, on every redelivery.
func TestTextRestoreAnchorsOnLiveNode(t *testing.T) {
	s, a, b := textPair(t, "a")
	textEdit(t, a, 1, 1, "b")
	textEdit(t, a, 2, 2, "c")
	textEdit(t, a, 1, 2, "")
	textEdit(t, a, 1, 2, "")
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, 2, b.doc.GarbageCollect(b.doc.VersionVector()))

	// Undo revives "c", right after the dead "b" that b has purged.
	require.NoError(t, a.doc.Undo())
	edit := pendingRestore(t, a)
	live := textOf(t, a.doc, "t").Nodes()[0]
	require.Equal(t, "a", live.Value().String())
	for _, pos := range []*crdt.RGATreeSplitNodePos{edit.From(), edit.To()} {
		require.Equal(t, live.ID().ToTestString(), pos.ID().ToTestString())
		require.Equal(t, 1, pos.RelativeOffset())
		_, err := textOf(t, b.doc, "t").NormalizePos(pos)
		require.NoError(t, err)
	}

	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, "ac", textString(t, a))
	require.Equal(t, "ac", textString(t, b))
}

// TestTextRestoreReadsToWhenFromIsPurged: a restore whose from names a dead
// node is still accepted, and placed from to when that node is gone here.
func TestTextRestoreReadsToWhenFromIsPurged(t *testing.T) {
	s, a, b := textPair(t, "a")
	textEdit(t, a, 1, 1, "b")
	textEdit(t, a, 2, 2, "c")
	textEdit(t, a, 1, 2, "")
	textEdit(t, a, 1, 2, "")
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, 2, b.doc.GarbageCollect(b.doc.VersionVector()))

	require.NoError(t, a.doc.Undo())
	dead := textOf(t, a.doc, "t").Nodes()[1]
	require.Equal(t, "b", dead.Value().String())
	require.NotNil(t, dead.RemovedAt())
	deliverFrom(t, a, b, dead)
	require.Equal(t, "ac", textString(t, b))
}

// TestTextRestoreShiftsNoStackedEntry: a remote restore edits no positional
// range, so it must not move the positions of stacked entries. Its from may
// name a purged piece of an insertion that has others left here; looked up
// through them it reads as an offset before to, and the span between the two
// was taken for removed text.
func TestTextRestoreShiftsNoStackedEntry(t *testing.T) {
	s, a, b := textPair(t, "abcdef")
	textEdit(t, b, 3, 3, "12")
	require.NoError(t, s.syncAll(2, false, a, b))
	require.NoError(t, b.doc.ClearHistory())
	textEdit(t, a, 5, 6, "") // "d"
	textEdit(t, a, 5, 6, "") // "e"
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, "abc12f", textString(t, b))

	// b holds a redo of "Z" at 5 and has purged "Z", "d" and "e".
	textEdit(t, b, 5, 5, "Z")
	require.NoError(t, b.doc.Undo())
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, 3, b.doc.GarbageCollect(b.doc.VersionVector()))

	// a revives "e" and names the dead "d" before it.
	require.NoError(t, a.doc.Undo())
	var dead *crdt.RGATreeSplitNode[*crdt.TextValue]
	for _, node := range textOf(t, a.doc, "t").Nodes() {
		if node.Value().String() == "d" {
			dead = node
		}
	}
	require.NotNil(t, dead)
	require.NotNil(t, dead.RemovedAt())
	deliverFrom(t, a, b, dead)
	require.Equal(t, "abc12ef", textString(t, b))

	require.NoError(t, b.doc.Redo())
	require.Equal(t, "abc12Zef", textString(t, b))
}

// TestTextUndoOfTypedRunIsNotQuadratic: undoing the deletion of a run typed
// character by character recreates one insertion per character. Each one used
// to walk the dead nodes after the run in search of earlier pieces of an
// insertion that has none, so the undo cost fragments x dead nodes.
//
// The cost of the dead nodes is measured against the same undo without them,
// so the speed of the machine cancels out. 2000 fragments before 2000 dead
// nodes took over 100 times the control; now they take about the same.
func TestTextUndoOfTypedRunIsNotQuadratic(t *testing.T) {
	const fragments = 2000
	run := func(dead int) gotime.Duration {
		d := document.New("text-undo-typed-run")
		update := func(f func(*json.Text)) {
			require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
				f(r.GetText("t"))
				return nil
			}))
		}
		require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewText("t").Edit(0, 0, "ab")
			return nil
		}))
		for i := range fragments {
			update(func(text *json.Text) { text.Edit(1+i, 1+i, "x") })
		}
		update(func(text *json.Text) { text.Edit(1, 1+fragments, "") })
		require.Equal(t, fragments, d.GarbageCollect(d.VersionVector()))
		if dead > 0 {
			update(func(text *json.Text) {
				for range dead {
					text.Edit(1, 1, "y")
				}
				text.Edit(1, 1+dead, "")
			})
			// Leaves the dead run and puts the deletion above on top.
			require.NoError(t, d.Undo())
			require.Equal(t, dead, d.GarbageLen())
		}

		start := gotime.Now()
		require.NoError(t, d.Undo())
		elapsed := gotime.Since(start)
		require.Len(t, d.Root().GetText("t").String(), fragments+2)
		return elapsed
	}
	best := func(dead int) gotime.Duration {
		least := run(dead)
		for range 2 {
			least = min(least, run(dead))
		}
		return least
	}

	control, withDead := best(0), best(fragments)
	t.Logf("control %v, with dead nodes %v", control, withDead)
	require.Less(t, withDead, 25*control)
}
