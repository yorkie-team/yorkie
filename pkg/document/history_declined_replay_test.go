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

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// declinedReplay returns a, whose next undo is declined: it would put back the
// value a set replaced, but b removed the element and a reported it. first is
// the change a made before the set.
func declinedReplay(
	t *testing.T, gc bool, init func(r *json.Object), target int, first func(arr *json.Array),
) (*advServer, *advClient, *advClient, *advClient) {
	t.Helper()
	srv, a, b, c := prTrio(t, init)
	prUpdate(t, a, first)
	prUpdate(t, a, func(arr *json.Array) { arr.SetString(target, "x2") })
	prSync(t, srv, gc, a, b, c)
	prUpdate(t, b, func(arr *json.Array) { arr.Delete(target) })
	prSync(t, srv, gc, b, a, c, b, a, c, b, a)
	require.Equal(t, gc, a.doc.GarbageLen() == 0)
	return srv, a, b, c
}

// TestDeclinedReplayReservesTicket: the reverse of a declined undo names the
// ticket its value would have had. The next undo must not give that ticket to
// the element it restores, or redoing both brings back the value b removed.
func TestDeclinedReplayReservesTicket(t *testing.T) {
	srv, a, b, c := declinedReplay(
		t, false,
		func(r *json.Object) { r.SetNewArray("arr").AddString("y", "x", "c") }, 0,
		func(arr *json.Array) { arr.Delete(0) },
	)
	require.Equal(t, `["c"]`, prArr(a))

	for _, step := range []struct {
		replay func() error
		want   string
	}{
		{a.doc.Undo, `["c"]`},
		{a.doc.Undo, `["y","c"]`},
		{a.doc.Redo, `["c"]`},
		{a.doc.Redo, `["c"]`},
	} {
		require.NoError(t, step.replay())
		require.Equal(t, step.want, prArr(a))
	}
	prDeliver(t, srv, a, b, c)
	require.Equal(t, `["c"]`, prArr(c))
}

// TestDeclinedReplaySendsNothing: reserving the ticket must not queue a change
// nor skip a client sequence, which the server rejects.
func TestDeclinedReplaySendsNothing(t *testing.T) {
	_, a, _, _ := declinedReplay(
		t, false,
		func(r *json.Object) { r.SetNewArray("arr").AddString("y", "x", "c") }, 0,
		func(arr *json.Array) { arr.Delete(0) },
	)
	prUpdate(t, a, func(arr *json.Array) { arr.AddString("d") })
	changes := a.doc.CreateChangePack().Changes
	require.Len(t, changes, 1)
	require.NoError(t, a.doc.Undo())
	before := a.doc.CreateChangePack().Changes
	require.Len(t, before, 2)

	require.NoError(t, a.doc.Undo())
	require.Len(t, a.doc.CreateChangePack().Changes, 2, "the declined undo sends nothing")

	prUpdate(t, a, func(arr *json.Array) { arr.AddString("e") })
	changes = a.doc.CreateChangePack().Changes
	require.Len(t, changes, 3)
	require.Equal(t, before[1].ClientSeq()+1, changes[2].ClientSeq())
	require.Equal(t, before[1].ID().Lamport()+2, changes[2].ID().Lamport())
}

// TestDeclinedReplayKeepsStackedAnchors: the undo in front of the declined one
// restores "y" behind the element the declined one targets. The declined undo
// restored nothing, so that anchor must keep its name.
func TestDeclinedReplayKeepsStackedAnchors(t *testing.T) {
	for _, gc := range []bool{false, true} {
		srv, a, b, c := declinedReplay(
			t, gc,
			func(r *json.Object) { r.SetNewArray("arr").AddString("a", "x", "y") }, 1,
			func(arr *json.Array) { arr.Delete(2) },
		)
		require.NoError(t, a.doc.Undo())
		require.Equal(t, `["a"]`, prArr(a), "gc=%v", gc)
		require.NoError(t, a.doc.Undo())
		require.Equal(t, `["a","y"]`, prArr(a), "gc=%v", gc)
		prDeliver(t, srv, a, b, c)
	}
}
