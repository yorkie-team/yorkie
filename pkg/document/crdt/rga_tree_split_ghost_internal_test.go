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

package crdt

import (
	goerrors "errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// ghostValue is a minimal ghostable run of characters for these tests: the
// ghost purge must work for any value that implements ghostable, not only
// FlatTokens. A ghost keeps its length and drops its characters.
type ghostValue struct {
	s     string
	n     int
	ghost bool
}

func newGhostValue(s string) *ghostValue { return &ghostValue{s: s, n: len(s)} }

func (v *ghostValue) Split(offset int) RGATreeSplitValue {
	tail := &ghostValue{n: v.n - offset, ghost: v.ghost}
	if !v.ghost {
		tail.s, v.s = v.s[offset:], v.s[:offset]
	}
	v.n = offset
	return tail
}

func (v *ghostValue) Len() int { return v.n }

func (v *ghostValue) DeepCopy() RGATreeSplitValue {
	c := *v
	return &c
}

func (v *ghostValue) String() string       { return v.s }
func (v *ghostValue) Marshal() string      { return v.s }
func (v *ghostValue) toTestString() string { return v.s }
func (v *ghostValue) DataSize() resource.DataSize {
	return resource.DataSize{Data: 2 * len(v.s)}
}

func (v *ghostValue) toGhost() { v.s, v.ghost = "", true }

// ghostFaults, when armed (in ghostFault), makes the ghostValues fail where
// validateRestore has passed, which only a broken invariant can do: fits
// answers false after fitsOK calls, and refill fails when refillFails.
type ghostFaults struct {
	armed       bool
	fitsOK      int
	calls       int
	refillFails bool
}

var ghostFault ghostFaults

func (v *ghostValue) fits(RGATreeSplitValue, int) bool {
	if ghostFault.armed {
		ghostFault.calls++
		return ghostFault.calls <= ghostFault.fitsOK
	}
	return true
}

func (v *ghostValue) refill(from RGATreeSplitValue, offset int) error {
	if ghostFault.armed && ghostFault.refillFails {
		return goerrors.New("refill fault")
	}
	v.s, v.ghost = from.String()[offset:offset+v.n], false
	return nil
}

func (v *ghostValue) isGhost() bool { return v.ghost }

func (v *ghostValue) canAbsorb(next RGATreeSplitValue) bool {
	n, ok := next.(*ghostValue)
	return ok && n.ghost
}

func (v *ghostValue) absorb(next RGATreeSplitValue) { v.n += next.(*ghostValue).n }

// ghostFixture is one replica's list of ghostValues and its ticket source.
type ghostFixture struct {
	t       *testing.T
	s       *RGATreeSplit[*ghostValue]
	lamport int64
}

var (
	ghostActorA = time.ActorID{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	ghostActorB = time.ActorID{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}
)

func newGhostFixture(t *testing.T, ghostPurge bool) *ghostFixture {
	s := NewRGATreeSplit(NewRGATreeSplitNode(initialNodeID, newGhostValue("")))
	s.SetGhostPurge(ghostPurge)
	return &ghostFixture{t: t, s: s}
}

func (f *ghostFixture) tick(actor time.ActorID) *time.Ticket {
	f.lamport++
	return time.NewTicket(f.lamport, 0, actor)
}

// edit replaces [from, to) with s (nothing when empty) as actor and returns
// the removed pairs, the removed spans an undo restores and the op's from.
func (f *ghostFixture) edit(
	actor time.ActorID, from, to int, s string,
) ([]GCPair, []restoreSpanValue[*ghostValue], *RGATreeSplitNodePos) {
	f.t.Helper()
	fromPos, toPos, err := f.s.createRange(from, to)
	require.NoError(f.t, err)
	content := newGhostValue(s) // empty for a deletion, as Text passes
	_, pairs, _, spans, err := f.s.edit(fromPos, toPos, content, f.tick(actor), nil)
	require.NoError(f.t, err)
	// The spans share the removed nodes' values. Callers turn them into the
	// reverse operation right away (Text.Edit makes RestoreSpans), so they
	// never see a later purge strip those values; copy them the same way.
	for i := range spans {
		spans[i].value = spans[i].value.DeepCopy().(*ghostValue)
	}
	return pairs, spans, fromPos
}

// purge purges every pair and returns what the purges left in live.
func (f *ghostFixture) purge(pairs []GCPair) resource.DataSize {
	f.t.Helper()
	var kept resource.DataSize
	for _, pair := range pairs {
		res, err := f.s.PurgeSized(pair.Child)
		require.NoError(f.t, err)
		kept.Add(res.Live)
		assert.Zero(f.t, res.GC)
	}
	return kept
}

func (f *ghostFixture) restore(
	actor time.ActorID, spans []restoreSpanValue[*ghostValue], from *RGATreeSplitNodePos,
) resource.DataSize {
	f.t.Helper()
	_, _, _, ghostDiff, err := f.s.restore(spans, from, f.tick(actor))
	require.NoError(f.t, err)
	return ghostDiff
}

func (f *ghostFixture) text() string {
	var b strings.Builder
	for _, node := range f.s.nodes() {
		if node.removedAt == nil {
			b.WriteString(node.value.s)
		}
	}
	return b.String()
}

func TestGhostPurge(t *testing.T) {
	t.Run("keeps the place and identity of a purged node", func(t *testing.T) {
		f := newGhostFixture(t, true)
		f.edit(ghostActorA, 0, 0, "abcd")
		pairs, _, _ := f.edit(ghostActorA, 1, 3, "")
		require.Len(t, pairs, 1)
		node := pairs[0].Child.(*RGATreeSplitNode[*ghostValue])
		id := node.ID()

		kept := f.purge(pairs)

		assert.Equal(t, "ad", f.text())
		assert.Same(t, node, f.s.FindNode(id), "the ghost is still found by its ID")
		assert.True(t, node.value.isGhost())
		assert.Equal(t, 2, node.value.Len(), "a ghost keeps its length")
		assert.Equal(t, node.DataSize(), kept, "what the ghost keeps is reported as live")
		assert.Zero(t, kept.Data, "the characters are gone")
	})

	t.Run("an undo after the purge revives the ghost in place", func(t *testing.T) {
		purged, kept := newGhostFixture(t, true), newGhostFixture(t, true)
		for _, f := range []*ghostFixture{purged, kept} {
			f.edit(ghostActorA, 0, 0, "abcd")
			f.edit(ghostActorB, 2, 2, "x") // a neighbour that is not purged
		}
		pairsP, spansP, fromP := purged.edit(ghostActorA, 1, 4, "")
		_, spansK, fromK := kept.edit(ghostActorA, 1, 4, "")
		purged.purge(pairsP)

		ghostDiff := purged.restore(ghostActorA, spansP, fromP)
		kept.restore(ghostActorA, spansK, fromK)

		assert.Equal(t, "abxcd", purged.text())
		assert.Equal(t, kept.s.ToTestString(), purged.s.ToTestString(),
			"the replica that purged ends where the one that did not")
		assert.True(t, ghostDiff.Meta < 0, "reviving takes the ghost's own size out of live")
	})

	t.Run("without ghost purging the node is unlinked", func(t *testing.T) {
		f := newGhostFixture(t, false)
		f.edit(ghostActorA, 0, 0, "abcd")
		pairs, _, _ := f.edit(ghostActorA, 1, 3, "")
		node := pairs[0].Child.(*RGATreeSplitNode[*ghostValue])

		kept := f.purge(pairs)

		assert.Equal(t, "ad", f.text())
		assert.Zero(t, kept)
		assert.NotContains(t, f.s.nodes(), node, "the node is gone")
	})
}

// plainValue is a run of characters that cannot be a ghost.
type plainValue struct{ s string }

func (v *plainValue) Split(offset int) RGATreeSplitValue {
	tail := &plainValue{s: v.s[offset:]}
	v.s = v.s[:offset]
	return tail
}
func (v *plainValue) Len() int                    { return len(v.s) }
func (v *plainValue) DeepCopy() RGATreeSplitValue { c := *v; return &c }
func (v *plainValue) String() string              { return v.s }
func (v *plainValue) Marshal() string             { return v.s }
func (v *plainValue) toTestString() string        { return v.s }
func (v *plainValue) DataSize() resource.DataSize {
	return resource.DataSize{Data: 2 * len(v.s)}
}

func TestGhostPurgeOfAValueThatCannotBeAGhost(t *testing.T) {
	// With ghost purging on, a value that cannot be a ghost is unlinked as
	// before: kept in place it would never be collected.
	s := NewRGATreeSplit(NewRGATreeSplitNode(initialNodeID, &plainValue{}))
	s.SetGhostPurge(true)
	tick := func(l int64) *time.Ticket { return time.NewTicket(l, 0, ghostActorA) }
	from, to, err := s.createRange(0, 0)
	require.NoError(t, err)
	_, _, _, _, err = s.edit(from, to, &plainValue{s: "abcd"}, tick(1), nil)
	require.NoError(t, err)
	from, to, err = s.createRange(1, 3)
	require.NoError(t, err)
	_, pairs, _, _, err := s.edit(from, to, &plainValue{}, tick(2), nil)
	require.NoError(t, err)
	require.Len(t, pairs, 1)
	node := pairs[0].Child.(*RGATreeSplitNode[*plainValue])

	res, err := s.PurgeSized(node)
	require.NoError(t, err)
	assert.Zero(t, res)
	assert.NotContains(t, s.nodes(), node, "the node is gone")
}

func TestGhostJoin(t *testing.T) {
	t.Run("joins neighbouring ghosts of one insertion and one actor", func(t *testing.T) {
		f := newGhostFixture(t, true)
		f.edit(ghostActorA, 0, 0, "abcd")
		pairsB, _, _ := f.edit(ghostActorA, 1, 2, "")
		pairsC, spansC, fromC := f.edit(ghostActorA, 1, 2, "")
		before := len(f.s.nodes())

		keptB := f.purge(pairsB)
		keptC := f.purge(pairsC)

		assert.Equal(t, before-1, len(f.s.nodes()), "the two ghosts are one node")
		left := pairsB[0].Child.(*RGATreeSplitNode[*ghostValue])
		assert.Equal(t, 2, left.value.Len())
		var total resource.DataSize
		total.Add(keptB, keptC)
		assert.Equal(t, left.DataSize(), total, "live holds one ghost, not two")

		// an undo of the second deletion revives only its part of the ghost
		f.restore(ghostActorA, spansC, fromC)
		assert.Equal(t, "acd", f.text())
	})

	t.Run("keeps ghosts of different actors apart", func(t *testing.T) {
		f := newGhostFixture(t, true)
		f.edit(ghostActorA, 0, 0, "abcd")
		pairsB, _, _ := f.edit(ghostActorA, 1, 2, "")
		pairsC, _, _ := f.edit(ghostActorB, 1, 2, "")
		before := len(f.s.nodes())

		f.purge(pairsB)
		f.purge(pairsC)

		assert.Equal(t, before, len(f.s.nodes()))
	})
}

func TestRootCollectCountsWhatAGhostKeeps(t *testing.T) {
	for _, ghostPurge := range []bool{false, true} {
		f := newGhostFixture(t, ghostPurge)
		f.edit(ghostActorA, 0, 0, "abcd")
		pairs, _, _ := f.edit(ghostActorA, 1, 3, "")
		node := pairs[0].Child.(*RGATreeSplitNode[*ghostValue])
		size := node.DataSize()

		root := NewRoot(NewObject(NewElementRHT(), time.InitialTicket))
		base := root.DocSize().Live // the root object itself
		// the node's size while it was live, without its removal ticket
		root.docSize.Live.Add(resource.DataSize{Data: size.Data, Meta: size.Meta - time.TicketSize})
		root.RegisterGCPair(pairs[0])
		require.Equal(t, size, root.DocSize().GC)

		vector := time.NewVersionVector()
		vector.Set(ghostActorA, f.lamport)
		n, err := root.GarbageCollect(vector)
		require.NoError(t, err)
		assert.Equal(t, 1, n)

		assert.Zero(t, root.DocSize().GC, "ghost purge %v", ghostPurge)
		live := root.DocSize().Live
		live.Sub(base)
		if ghostPurge {
			assert.Equal(t, node.DataSize(), live, "the ghost stays in live")
		} else {
			assert.Zero(t, live)
		}
	}
}

// TestGhostRestoreFailingMidway covers a restore that fails after
// validateRestore passed, which only a broken invariant can make: the
// error is not the refusal of a bad span (whose caller drops the results
// as if nothing changed), and what was done before it is returned and
// accounted.
func TestGhostRestoreFailingMidway(t *testing.T) {
	// "ab" is removed and kept as a tombstone, "cd" removed and purged into
	// a ghost; the undo restores both spans, "ab" first.
	setup := func(t *testing.T) (*ghostFixture, []restoreSpanValue[*ghostValue], *RGATreeSplitNodePos) {
		f := newGhostFixture(t, true)
		f.edit(ghostActorA, 0, 0, "abcdef")
		_, spansAB, from := f.edit(ghostActorA, 0, 2, "")
		pairsCD, spansCD, _ := f.edit(ghostActorA, 0, 2, "")
		f.purge(pairsCD)
		require.Equal(t, "ef", f.text())
		return f, append(spansAB, spansCD...), from
	}
	t.Cleanup(func() { ghostFault = ghostFaults{} })

	t.Run("a ghost refused past the check", func(t *testing.T) {
		f, spans, from := setup(t)
		// validateRestore asks each of the two pieces, the restore the ghost
		ghostFault = ghostFaults{armed: true, fitsOK: 2}
		untombstoned, _, _, _, err := f.s.restore(spans, from, f.tick(ghostActorA))
		ghostFault.armed = false
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrInvalidRestoreValue, "not a refusal before anything changed")
		require.Len(t, untombstoned, 1)
		assert.Equal(t, "ab", untombstoned[0].value.s)
		assert.Equal(t, "abef", f.text())
	})

	t.Run("a refill failing past the check", func(t *testing.T) {
		f, spans, from := setup(t)
		// live counts the live nodes and the ghosts, counted from scratch
		live := func() resource.DataSize {
			var size resource.DataSize
			for _, node := range f.s.nodes() {
				if node.removedAt == nil || node.value.isGhost() {
					size.Add(node.DataSize())
				}
			}
			return size
		}
		before := live()
		ghostFault = ghostFaults{armed: true, fitsOK: 100, refillFails: true}
		untombstoned, _, _, ghostDiff, err := f.s.restore(spans, from, f.tick(ghostActorA))
		ghostFault.armed = false
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrInvalidRestoreValue, "not a refusal before anything changed")
		// the ghost is reported, so its pair is released, but stays counted
		// in live once
		require.Len(t, untombstoned, 2)
		total := ghostDiff
		for _, node := range untombstoned {
			total.Add(node.DataSize())
		}
		after := live()
		after.Sub(before)
		assert.Equal(t, after, total)
	})
}
