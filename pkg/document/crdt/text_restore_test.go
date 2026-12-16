/*
 * Copyright 2024 The Yorkie Authors. All rights reserved.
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

package crdt_test

import (
	"strings"

	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/test/helper"
)

// Identity-preserving restore tests. These mirror the JS SDK verification
// harness (docs/design/undo-redo.md, "Overlapping Undo Content
// Duplication"): overlapping deletions that both undo must converge on the
// original content exactly once, independent of restore arrival order.

var restoreActor, _ = time.ActorIDFromHex("000000000000000000000000")

func tick(lamport int64) *time.Ticket {
	return time.NewTicket(lamport, 0, restoreActor)
}

// seededText builds "0123456789" as a single insertion (createdAt = seed)
// and returns the text plus that seed ticket. Both replicas call this with
// identical tickets, so node identities match across replicas.
func seededText(t *testing.T, seed *time.Ticket) *crdt.Text {
	text := crdt.NewText(crdt.NewRGATreeSplit(crdt.InitialTextNode()), time.InitialTicket)
	from, to, err := text.CreateRange(0, 0)
	assert.NoError(t, err)
	_, _, _, _, _, err = text.Edit(from, to, "0123456789", nil, seed, nil)
	assert.NoError(t, err)
	assert.Equal(t, "0123456789", text.String())
	return text
}

// deleteRange tombstones [from, to) of the current visible text.
func deleteRange(t *testing.T, text *crdt.Text, from, to int, at *time.Ticket) {
	f, e, err := text.CreateRange(from, to)
	assert.NoError(t, err)
	_, _, _, _, _, err = text.Edit(f, e, "", nil, at, nil)
	assert.NoError(t, err)
}

// restoreSpans revives spans and asserts the restore itself reported no error.
func restoreSpans(t *testing.T, text *crdt.Text, spans []*crdt.RestoreSpan, at *time.Ticket) {
	t.Helper()
	_, _, _, _, err := text.Restore(spans, at, nil)
	assert.NoError(t, err)
}

// retombstoneSpans re-removes spans and asserts no error.
func retombstoneSpans(t *testing.T, text *crdt.Text, spans []*crdt.RestoreSpan, at *time.Ticket) {
	t.Helper()
	_, _, _, _, err := text.Retombstone(spans, at, nil)
	assert.NoError(t, err)
}

func TestTextRestore(t *testing.T) {
	// d1 deletes [4,6)="45", d2 deletes [2,8)="234567" (the doc example).
	spanD1 := func(seed *time.Ticket) []*crdt.RestoreSpan {
		return []*crdt.RestoreSpan{{CreatedAt: seed, Start: 4, End: 6, Content: "45"}}
	}
	spanD2 := func(seed *time.Ticket) []*crdt.RestoreSpan {
		return []*crdt.RestoreSpan{{CreatedAt: seed, Start: 2, End: 8, Content: "234567"}}
	}

	t.Run("overlapping undo converges in both restore orders", func(t *testing.T) {
		seed := tick(1)

		// Replica A: restore u1 then u2.
		a := seededText(t, seed)
		// Compute both ranges on the original, then apply both deletes.
		af1, af2, _ := a.CreateRange(4, 6)
		ag1, ag2, _ := a.CreateRange(2, 8)
		_, _, _, _, _, err := a.Edit(af1, af2, "", nil, tick(2), nil)
		assert.NoError(t, err)
		_, _, _, _, _, err = a.Edit(ag1, ag2, "", nil, tick(3), nil)
		assert.NoError(t, err)
		assert.Equal(t, "0189", a.String())
		restoreSpans(t, a, spanD1(seed), tick(4))
		restoreSpans(t, a, spanD2(seed), tick(5))

		// Replica B: identical deletes, restore u2 then u1.
		b := seededText(t, seed)
		bf1, bf2, _ := b.CreateRange(4, 6)
		bg1, bg2, _ := b.CreateRange(2, 8)
		_, _, _, _, _, err = b.Edit(bf1, bf2, "", nil, tick(2), nil)
		assert.NoError(t, err)
		_, _, _, _, _, err = b.Edit(bg1, bg2, "", nil, tick(3), nil)
		assert.NoError(t, err)
		restoreSpans(t, b, spanD2(seed), tick(5))
		restoreSpans(t, b, spanD1(seed), tick(4))

		assert.Equal(t, "0123456789", a.String(), "replica A")
		assert.Equal(t, "0123456789", b.String(), "replica B")
		assert.True(t, a.RGATreeSplit().CheckWeight(), "A weights")
		assert.True(t, b.RGATreeSplit().CheckWeight(), "B weights")
	})

	t.Run("only one side undone restores just its content", func(t *testing.T) {
		seed := tick(1)
		text := seededText(t, seed)
		f1, f2, _ := text.CreateRange(4, 6)
		g1, g2, _ := text.CreateRange(2, 8)
		_, _, _, _, _, _ = text.Edit(f1, f2, "", nil, tick(2), nil)
		_, _, _, _, _, _ = text.Edit(g1, g2, "", nil, tick(3), nil)

		// Undo only d1: it clears the tombstone on the "45" nodes, so "45"
		// reappears while "23"/"67" stay tombstoned by d2 (design doc's
		// "Order B": "01" + "45" + "89").
		restoreSpans(t, text, spanD1(seed), tick(4))
		assert.Equal(t, "014589", text.String())
		// Undo d2 as well: the full range comes back exactly once.
		restoreSpans(t, text, spanD2(seed), tick(5))
		assert.Equal(t, "0123456789", text.String())
	})

	t.Run("partial overlap [4,6) x [2,5)", func(t *testing.T) {
		seed := tick(1)
		text := seededText(t, seed)
		f1, f2, _ := text.CreateRange(4, 6)
		g1, g2, _ := text.CreateRange(2, 5)
		_, _, _, _, _, _ = text.Edit(f1, f2, "", nil, tick(2), nil)
		_, _, _, _, _, _ = text.Edit(g1, g2, "", nil, tick(3), nil)
		assert.Equal(t, "016789", text.String())

		restoreSpans(t, text, []*crdt.RestoreSpan{{CreatedAt: seed, Start: 4, End: 6, Content: "45"}}, tick(4))
		restoreSpans(t, text, []*crdt.RestoreSpan{{CreatedAt: seed, Start: 2, End: 5, Content: "234"}}, tick(5))
		assert.Equal(t, "0123456789", text.String())
		assert.True(t, text.RGATreeSplit().CheckWeight())
	})

	t.Run("redo (retombstone) then undo again", func(t *testing.T) {
		seed := tick(1)
		text := seededText(t, seed)
		deleteRange(t, text, 4, 6, tick(2))
		assert.Equal(t, "01236789", text.String())

		restoreSpans(t, text, spanD1(seed), tick(3))
		assert.Equal(t, "0123456789", text.String())

		retombstoneSpans(t, text, spanD1(seed), tick(4))
		assert.Equal(t, "01236789", text.String())

		restoreSpans(t, text, spanD1(seed), tick(5))
		assert.Equal(t, "0123456789", text.String())
		assert.True(t, text.RGATreeSplit().CheckWeight())
	})

	t.Run("duplicate restore is a no-op (idempotent)", func(t *testing.T) {
		seed := tick(1)
		text := seededText(t, seed)
		deleteRange(t, text, 4, 6, tick(2))
		restoreSpans(t, text, spanD1(seed), tick(3))
		restoreSpans(t, text, spanD1(seed), tick(3)) // duplicate delivery
		assert.Equal(t, "0123456789", text.String())
		assert.True(t, text.RGATreeSplit().CheckWeight())
	})
}

// TestTextRestoreExecuteAfterGC exercises the full server execution path:
// delete + restore as operations.Edit routed through Execute, with a GC
// purge between the deletes and the undos. This is the case that killed
// the earlier "resurrect" approach (purged tombstones cannot be
// un-tombstoned); identity-preserving restore recreates them from the
// carried span content instead. Both restore orders must converge.
func TestTextRestoreExecuteAfterGC(t *testing.T) {
	build := func(seed *time.Ticket) (*crdt.Root, *crdt.Text, *time.Ticket) {
		textTicket := tick(1)
		text := crdt.NewText(crdt.NewRGATreeSplit(crdt.InitialTextNode()), textTicket)
		from, to, err := text.CreateRange(0, 0)
		assert.NoError(t, err)
		_, _, _, _, _, err = text.Edit(from, to, "0123456789", nil, seed, nil)
		assert.NoError(t, err)

		root := helper.TestRoot()
		root.RegisterElement(text, root.Object())
		return root, text, textTicket
	}

	del := func(t *testing.T, root *crdt.Root, text *crdt.Text, parent *time.Ticket, from, to int, at *time.Ticket) {
		f, e, err := text.CreateRange(from, to)
		assert.NoError(t, err)
		op := operations.NewEdit(parent, f, e, "", nil, at)
		_, err = op.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)
	}

	restore := func(t *testing.T, root *crdt.Root, parent *time.Ticket, spans []*crdt.RestoreSpan, at *time.Ticket) {
		// A restore op is identity-addressed; its from/to positions are
		// unused by the restore path except as a recreation fallback anchor.
		op := operations.NewRestoreEdit(parent, nil, nil, at, spans, crdt.RestoreModeRestore, nil)
		_, err := op.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)
	}

	spanD1 := func(seed *time.Ticket) []*crdt.RestoreSpan {
		return []*crdt.RestoreSpan{{CreatedAt: seed, Start: 4, End: 6, Content: "45"}}
	}
	spanD2 := func(seed *time.Ticket) []*crdt.RestoreSpan {
		return []*crdt.RestoreSpan{{CreatedAt: seed, Start: 2, End: 8, Content: "234567"}}
	}

	run := func(t *testing.T, restoreU1First bool) resource.DocSize {
		seed := tick(1000) // distinct from ticket lamports used elsewhere
		root, text, parent := build(seed)

		// Concurrent overlapping deletes: compute both ranges on the
		// original, then apply both.
		f1, e1, _ := text.CreateRange(4, 6)
		f2, e2, _ := text.CreateRange(2, 8)
		op1 := operations.NewEdit(parent, f1, e1, "", nil, tick(1001))
		op2 := operations.NewEdit(parent, f2, e2, "", nil, tick(1002))
		_, err := op1.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)
		_, err = op2.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)
		assert.Equal(t, "0189", text.String())

		// Purge tombstones: the "234567" run is physically removed.
		n, err := root.GarbageCollect(helper.MaxVersionVector(restoreActor))
		assert.NoError(t, err)
		assert.Positive(t, n, "some tombstones should be purged")

		if restoreU1First {
			restore(t, root, parent, spanD1(seed), tick(1003))
			restore(t, root, parent, spanD2(seed), tick(1004))
		} else {
			restore(t, root, parent, spanD2(seed), tick(1003))
			restore(t, root, parent, spanD1(seed), tick(1004))
		}

		assert.Equal(t, "0123456789", text.String())
		assert.True(t, text.RGATreeSplit().CheckWeight())

		// The restores un-tombstone every remaining piece, so nothing should
		// be left registered for GC and docSize.GC must drain to zero (see
		// TestTextTombstoneSplitGC in gc_split_leak_test.go for the same
		// invariant across replicas).
		assert.Equal(t, 0, root.GarbageLen())
		assert.Equal(t, resource.DataSize{}, root.DocSize().GC)

		return root.DocSize()
	}

	var docSize1, docSize2 resource.DocSize
	t.Run("restore u1 then u2 after purge", func(t *testing.T) { docSize1 = run(t, true) })
	t.Run("restore u2 then u1 after purge", func(t *testing.T) { docSize2 = run(t, false) })

	// Restoring the smaller span first, when the larger span still fully
	// covers it as one gap, recreates fewer, larger fragments than the
	// reverse order (which recreates the larger span, then finds the
	// smaller one already live and skips it) — so Live.Meta legitimately
	// differs by fragment count between orders. Live.Data (visible content
	// bytes) is not: assert that instead, mirroring TestTextTombstoneSplitGC's
	// docSize-equality check without over-asserting on an implementation
	// detail that's allowed to vary.
	assert.Equal(t, docSize1.Live.Data, docSize2.Live.Data,
		"restore order must not affect visible content size")

	// keep del reachable for readers extending the matrix
	_ = del
}

// TestTextRestoreDocSizeAccounting pins the GC-size accounting of a partial
// restore, which splits a tombstone (isolateRange) to un-tombstone a middle
// piece. If the split-born target's GC pair is dropped instead of registered
// then un-registered, the original tombstone's size is left in docSize.GC and
// leaks. Purging every remaining tombstone must bring docSize.GC to exactly
// zero.
func TestTextRestoreDocSizeAccounting(t *testing.T) {
	seed := tick(2000)
	textTicket := tick(1)
	text := crdt.NewText(crdt.NewRGATreeSplit(crdt.InitialTextNode()), textTicket)
	root := helper.TestRoot()
	root.RegisterElement(text, root.Object())

	exec := func(from, to int, content string, at *time.Ticket) {
		f, e, err := text.CreateRange(from, to)
		assert.NoError(t, err)
		op := operations.NewEdit(textTicket, f, e, content, nil, at)
		_, err = op.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)
	}

	exec(0, 0, "0123456789", seed) // seed through Execute so docSize tracks it
	exec(2, 8, "", tick(2001))     // delete "234567" → single tombstone [2,8)
	assert.Equal(t, "0189", text.String())

	// Partial restore of the middle "45": splits the [2,8) tombstone into
	// [2,4) + [4,6) + [6,8) and un-tombstones [4,6) (the split-born target).
	restoreOp := operations.NewRestoreEdit(textTicket, nil, nil, tick(2002),
		[]*crdt.RestoreSpan{{CreatedAt: seed, Start: 4, End: 6, Content: "45"}},
		crdt.RestoreModeRestore, nil)
	_, err := restoreOp.Execute(root, operations.OpSourceRemote, nil)
	assert.NoError(t, err)
	assert.Equal(t, "014589", text.String())

	// Purge the two remaining tombstones [2,4) and [6,8). If the target's
	// pair accounting leaked, docSize.GC would retain the "45" size here.
	_, err = root.GarbageCollect(helper.MaxVersionVector(restoreActor))
	assert.NoError(t, err)
	assert.Equal(t, 0, root.GarbageLen())

	gc := root.DocSize().GC
	assert.Zero(t, gc.Data, "GC data must be zero after purging all tombstones")
	assert.Zero(t, gc.Meta, "GC meta must be zero after purging all tombstones")
	assert.Equal(t, "014589", text.String())
}

// TestTextRestoreAfterGCKeepsOrderAcrossInsertions reproduces wafflebase#629:
// text typed character-by-character makes each character its own single-char
// insertion (distinct createdAt, offset 0). Deleting a contiguous run and then
// restoring it after the tombstones were GC-purged forces every character down
// the recreate path. Because no character shares an insertion with any other,
// none of the same-insertion anchor rungs fire; each fragment must chain after
// the one placed just before it, or the run comes back reversed
// ("my name" -> "eman ym"). Unlike TestTextRestoreExecuteAfterGC (a single
// "0123456789" insertion, one recreate), this exercises the multi-fragment
// ordering the chain anchor exists for.
func TestTextRestoreAfterGCKeepsOrderAcrossInsertions(t *testing.T) {
	const s = "hello my name is"
	textTicket := tick(1)
	text := crdt.NewText(crdt.NewRGATreeSplit(crdt.InitialTextNode()), textTicket)
	root := helper.TestRoot()
	root.RegisterElement(text, root.Object())

	// Type char by char: each Edit is a distinct insertion (createdAt = tick).
	charAt := make([]*time.Ticket, len(s))
	for i := range len(s) {
		charAt[i] = tick(int64(2000 + i))
		f, e, err := text.CreateRange(i, i)
		assert.NoError(t, err)
		_, _, _, _, _, err = text.Edit(f, e, string(s[i]), nil, charAt[i], nil)
		assert.NoError(t, err)
	}
	assert.Equal(t, s, text.String())

	// Delete the contiguous run "my name" ([6,13)).
	f, e, err := text.CreateRange(6, 13)
	assert.NoError(t, err)
	op := operations.NewEdit(textTicket, f, e, "", nil, tick(3000))
	_, err = op.Execute(root, operations.OpSourceRemote, nil)
	assert.NoError(t, err)
	assert.Equal(t, "hello  is", text.String())

	// Purge the tombstones so restore must recreate rather than un-tombstone.
	n, err := root.GarbageCollect(helper.MaxVersionVector(restoreActor))
	assert.NoError(t, err)
	assert.Positive(t, n, "the deleted run should be purged")

	// The reverse op carries the delete's left boundary as its `from`, the
	// fallback anchor for the first recreated fragment (its whole insertion is
	// purged). Resolve it against the current (post-delete) text.
	restoreFrom, _, err := text.CreateRange(6, 6)
	assert.NoError(t, err)

	// One restore span per deleted character, in document order — exactly what
	// the client's reverse op carries.
	spans := make([]*crdt.RestoreSpan, 0, 7)
	for i := 6; i < 13; i++ {
		spans = append(spans, &crdt.RestoreSpan{
			CreatedAt: charAt[i], Start: 0, End: 1, Content: string(s[i]),
		})
	}
	restoreOp := operations.NewRestoreEdit(textTicket, restoreFrom, nil, tick(3001),
		spans, crdt.RestoreModeRestore, nil)
	_, err = restoreOp.Execute(root, operations.OpSourceRemote, helper.MaxVersionVector(restoreActor))
	assert.NoError(t, err)

	assert.Equal(t, s, text.String(),
		"a purged multi-insertion run must be recreated in document order, not reversed")
	assert.True(t, text.RGATreeSplit().CheckWeight())
}

// victimActor is a distinct identity used to forge cross-actor restore spans
// in the security test below.
var victimActor, _ = time.ActorIDFromHex("000000000000000000000001")

// TestTextRestoreRejectsForgedIdentity verifies that Edit.Execute rejects a
// restore span whose node identity the acting change could not causally have
// observed. Because Edit.Execute runs restore into authoritative server state,
// without this guard a client could materialize a live node under a forged
// (actor, lamport) identity carrying attacker-chosen content. The version
// vector is the change's causal knowledge; an empty one marks the trusted
// local path and is exercised by the other tests here (Execute(root, nil)).
func TestTextRestoreRejectsForgedIdentity(t *testing.T) {
	build := func() (*crdt.Root, *crdt.Text, *time.Ticket) {
		textTicket := tick(1)
		text := crdt.NewText(crdt.NewRGATreeSplit(crdt.InitialTextNode()), textTicket)
		root := helper.TestRoot()
		root.RegisterElement(text, root.Object())
		f, e, err := text.CreateRange(0, 0)
		assert.NoError(t, err)
		ins := operations.NewEdit(textTicket, f, e, "0123456789", nil, tick(1000))
		_, err = ins.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)
		return root, text, textTicket
	}

	forged := func(createdAt *time.Ticket) []*crdt.RestoreSpan {
		return []*crdt.RestoreSpan{{CreatedAt: createdAt, Start: 4, End: 6, Content: "XY"}}
	}

	t.Run("rejects an actor absent from the change's version vector", func(t *testing.T) {
		root, text, parent := build()
		op := operations.NewRestoreEdit(parent, nil, nil, tick(2000),
			forged(time.NewTicket(3, 0, victimActor)), crdt.RestoreModeRestore, nil)
		// The acting change knows only restoreActor, never victimActor.
		vv := helper.VersionVectorOf(map[time.ActorID]int64{restoreActor: time.MaxLamport})
		_, err := op.Execute(root, operations.OpSourceRemote, vv)
		assert.ErrorIs(t, err, operations.ErrUnknownRestoreIdentity)
		assert.Equal(t, "0123456789", text.String(), "state must be untouched on rejection")
	})

	t.Run("rejects a lamport beyond the change's knowledge of that actor", func(t *testing.T) {
		root, text, parent := build()
		op := operations.NewRestoreEdit(parent, nil, nil, tick(2000),
			forged(time.NewTicket(999, 0, victimActor)), crdt.RestoreModeRestore, nil)
		// The change has observed victimActor only up to lamport 5, so a span
		// claiming lamport 999 could not describe a node it ever saw.
		vv := helper.VersionVectorOf(map[time.ActorID]int64{
			restoreActor: time.MaxLamport,
			victimActor:  5,
		})
		_, err := op.Execute(root, operations.OpSourceRemote, vv)
		assert.ErrorIs(t, err, operations.ErrUnknownRestoreIdentity)
		assert.Equal(t, "0123456789", text.String(), "state must be untouched on rejection")
	})

	t.Run("admits an identity the change causally knows", func(t *testing.T) {
		root, text, parent := build()
		vv := helper.MaxVersionVector(restoreActor)

		f, e, err := text.CreateRange(4, 6)
		assert.NoError(t, err)
		del := operations.NewEdit(parent, f, e, "", nil, tick(1001))
		_, err = del.Execute(root, operations.OpSourceRemote, vv)
		assert.NoError(t, err)
		assert.Equal(t, "01236789", text.String())

		// The span revives the seed insertion (restoreActor, lamport 1000),
		// which the change has observed, so validation admits it.
		op := operations.NewRestoreEdit(parent, nil, nil, tick(1002),
			[]*crdt.RestoreSpan{{CreatedAt: tick(1000), Start: 4, End: 6, Content: "45"}},
			crdt.RestoreModeRestore, nil)
		_, err = op.Execute(root, operations.OpSourceRemote, vv)
		assert.NoError(t, err)
		assert.Equal(t, "0123456789", text.String())
	})
}

// TestTextRestoreTwoReplicaPurgedInsertion covers the corner the author flags
// as the one non-replica-invariant anchor rule: when an entire insertion is
// GC-purged, no piece survives to anchor recreated fragments against, so
// findRestoreAnchor falls back to the deterministic head (rule (d)) for the
// first fragment and keys on the already-recreated fragment for the rest. Two
// replicas that restore the two halves in opposite orders must still converge.
func TestTextRestoreTwoReplicaPurgedInsertion(t *testing.T) {
	seed := tick(3000)

	// buildPurged returns a replica whose whole "0123456789" insertion has
	// been deleted and physically purged, so restore must recreate from the
	// carried span content and place fragments by identity alone.
	buildPurged := func() (*crdt.Root, *crdt.Text, *time.Ticket) {
		textTicket := tick(1)
		text := crdt.NewText(crdt.NewRGATreeSplit(crdt.InitialTextNode()), textTicket)
		root := helper.TestRoot()
		root.RegisterElement(text, root.Object())

		f, e, err := text.CreateRange(0, 0)
		assert.NoError(t, err)
		ins := operations.NewEdit(textTicket, f, e, "0123456789", nil, seed)
		_, err = ins.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)

		f, e, err = text.CreateRange(0, 10)
		assert.NoError(t, err)
		del := operations.NewEdit(textTicket, f, e, "", nil, tick(3001))
		_, err = del.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)
		assert.Equal(t, "", text.String())

		n, err := root.GarbageCollect(helper.MaxVersionVector(restoreActor))
		assert.NoError(t, err)
		assert.Positive(t, n, "the whole insertion should be purged")
		return root, text, textTicket
	}

	restore := func(root *crdt.Root, parent *time.Ticket, span *crdt.RestoreSpan, at *time.Ticket) {
		op := operations.NewRestoreEdit(parent, nil, nil, at,
			[]*crdt.RestoreSpan{span}, crdt.RestoreModeRestore, nil)
		_, err := op.Execute(root, operations.OpSourceRemote, nil)
		assert.NoError(t, err)
	}

	left := &crdt.RestoreSpan{CreatedAt: seed, Start: 0, End: 5, Content: "01234"}
	right := &crdt.RestoreSpan{CreatedAt: seed, Start: 5, End: 10, Content: "56789"}

	// Replica A restores left-then-right; replica B right-then-left.
	rootA, textA, parentA := buildPurged()
	restore(rootA, parentA, left, tick(3002))
	restore(rootA, parentA, right, tick(3003))

	rootB, textB, parentB := buildPurged()
	restore(rootB, parentB, right, tick(3002))
	restore(rootB, parentB, left, tick(3003))

	assert.Equal(t, "0123456789", textA.String())
	assert.Equal(t, textA.String(), textB.String(),
		"replicas must converge regardless of restore arrival order")
	assert.True(t, textA.RGATreeSplit().CheckWeight())
	assert.True(t, textB.RGATreeSplit().CheckWeight())
}

// TestTextRestoreDocSizeReversibleAcrossUndoRedoCycle ports
// text_restore_convergence_test.ts's "reverses GC accounting exactly across
// delete/undo/redo/undo" (found missing in the Task 21 parity re-audit).
// unregisterGCPair (revive) must reverse registerGCPair (tombstone) bit for
// bit, including the TimeTicketSize meta term, or docSize drifts across
// undo/redo cycles -- distinct from TestTextRestoreDocSizeAccounting above,
// which checks docSize.GC reaches zero after a physical purge; this checks
// the tombstone/revive bookkeeping is exactly reversible with no purge
// involved at all, across two full cycles.
func TestTextRestoreDocSizeReversibleAcrossUndoRedoCycle(t *testing.T) {
	seed := tick(4000)
	textTicket := tick(1)
	text := crdt.NewText(crdt.NewRGATreeSplit(crdt.InitialTextNode()), textTicket)
	root := helper.TestRoot()
	root.RegisterElement(text, root.Object())

	f, e, err := text.CreateRange(0, 0)
	assert.NoError(t, err)
	insertOp := operations.NewEdit(textTicket, f, e, "0123456789", nil, seed)
	_, err = insertOp.Execute(root, operations.OpSourceRemote, nil)
	assert.NoError(t, err)

	// Delete "45" -> tombstone -> registerGCPair.
	f, e, err = text.CreateRange(4, 6)
	assert.NoError(t, err)
	deleteOp := operations.NewEdit(textTicket, f, e, "", nil, tick(4001))
	_, err = deleteOp.Execute(root, operations.OpSourceRemote, nil)
	assert.NoError(t, err)
	assert.Equal(t, "01236789", text.String())
	deleted := root.DocSize()
	assert.NotEqual(t, resource.DataSize{}, deleted.GC, "delete registers GC")

	span := []*crdt.RestoreSpan{{CreatedAt: seed, Start: 4, End: 6, Content: "45"}}

	// Undo: revive -> unregisterGCPair.
	restoreOp := operations.NewRestoreEdit(textTicket, nil, nil, tick(4002),
		span, crdt.RestoreModeRestore, nil)
	_, err = restoreOp.Execute(root, operations.OpSourceRemote, nil)
	assert.NoError(t, err)
	assert.Equal(t, "0123456789", text.String())
	revived := root.DocSize()
	assert.Equal(t, resource.DataSize{}, revived.GC,
		"revive must drain the tombstoned size out of GC, including the meta term")

	// Redo: re-tombstone -> registerGCPair again. RestoreModeRetombstone
	// swaps the role of the two span fields (Edit.Execute), so the span to
	// retombstone is passed as restoreSpans here, mirroring how a real
	// TreeEdit/Edit redo reverse is built from the undo's own span set.
	retombstoneOp := operations.NewRestoreEdit(textTicket, nil, nil, tick(4003),
		span, crdt.RestoreModeRetombstone, nil)
	_, err = retombstoneOp.Execute(root, operations.OpSourceRemote, nil)
	assert.NoError(t, err)
	assert.Equal(t, "01236789", text.String())
	assert.Equal(t, deleted, root.DocSize(),
		"redo must reproduce the tombstoned docSize exactly, including meta")

	// Undo again: revive once more.
	restoreOp2 := operations.NewRestoreEdit(textTicket, nil, nil, tick(4004),
		span, crdt.RestoreModeRestore, nil)
	_, err = restoreOp2.Execute(root, operations.OpSourceRemote, nil)
	assert.NoError(t, err)
	assert.Equal(t, "0123456789", text.String())
	assert.Equal(t, revived, root.DocSize(),
		"the revived docSize is bit-identical across cycles, including meta")
}

// TestTextEditRemovedSpansInDocumentOrder pins the order of the spans a
// removal returns: restore anchors each recreated fragment after the one
// before it, so the reverse of an edit has to list them left to right.
func TestTextEditRemovedSpansInDocumentOrder(t *testing.T) {
	text := seededText(t, tick(1))
	for i, pos := range []int{8, 6, 4, 2} {
		from, to, err := text.CreateRange(pos, pos)
		assert.NoError(t, err)
		_, _, _, _, _, err = text.Edit(from, to, "x", nil, tick(int64(2+i)), nil)
		assert.NoError(t, err)
	}
	assert.Equal(t, "01x23x45x67x89", text.String())

	from, to, err := text.CreateRange(0, 14)
	assert.NoError(t, err)
	_, _, _, _, spans, err := text.Edit(from, to, "", nil, tick(10), nil)
	assert.NoError(t, err)

	var removed strings.Builder
	for _, span := range spans {
		removed.WriteString(span.Content)
	}
	assert.Equal(t, "01x23x45x67x89", removed.String())
}

// TestTextRemovalKeepsOneUncancelledRemovalPerActor pins that a removal by
// an actor that already holds an uncancelled one is not recorded: only a
// change that leaves its own earlier removal out of its vector can send it.
func TestTextRemovalKeepsOneUncancelledRemovalPerActor(t *testing.T) {
	text := seededText(t, tick(1))
	from, to, err := text.CreateRange(2, 4)
	assert.NoError(t, err)
	_, _, _, _, _, err = text.Edit(from, to, "", nil, tick(2), nil)
	assert.NoError(t, err)

	// The same actor removes [1,3) of "01456789" again, with a vector that
	// knows the insertion but not its own removal of "23".
	from, to, err = text.CreateRange(1, 3)
	assert.NoError(t, err)
	vector := time.NewVersionVector()
	vector.Set(restoreActor, 1)
	_, _, _, _, _, err = text.Edit(from, to, "", nil, tick(5), vector)
	assert.NoError(t, err)

	for _, node := range text.Nodes() {
		if node.ID().Offset() == 2 {
			assert.Equal(t, 0, node.RemovedAt().Compare(tick(2)))
			assert.Empty(t, node.RemovalEvents())
		}
	}
}

// TestRetombstoneReportsNothingTombstoned pins the second return value of
// Retombstone, which Edit.Execute feeds to ExecutionResult.Observable (and
// so to the redo-stack clear). A redo that re-removes a span another actor
// already tombstoned -- by a deletion the redo never saw -- splits that
// tombstone and hands back the born-dead remainders as GC pairs, but
// nothing went live->dead. Reading `len(pairs) > 0` instead would report
// those bookkeeping remainders as an observable change.
func TestRetombstoneReportsNothingTombstoned(t *testing.T) {
	other, err := time.ActorIDFromHex("000000000000000000000001")
	assert.NoError(t, err)

	seed := tick(1)
	text := seededText(t, seed)
	// A deletion by `other` that the redo below has not seen.
	deleteRange(t, text, 2, 8, time.NewTicket(2, 0, other))
	assert.Equal(t, "0189", text.String())

	// The redo's view knows the insertion, not `other`'s deletion.
	vector := time.NewVersionVector()
	vector.Set(restoreActor, 3)
	spans := []*crdt.RestoreSpan{{CreatedAt: seed, Start: 4, End: 6, Content: "45"}}
	pairs, tombstoned, _, recorded, err := text.Retombstone(spans, tick(3), vector)
	assert.NoError(t, err)

	assert.False(t, tombstoned, "no live piece went live->dead")
	assert.NotEmpty(t, pairs, "the split's born-dead remainders are still returned")
	assert.Len(t, recorded, 1)
}
