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
	"strconv"
	"strings"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// TestTextRestoreKeepsPieceOrder: pieces of one insertion never swap. "x" and
// "d" are one insertion with "c" typed in front of it. A replica that purged
// "d" puts it back after "x", although the piece restored just before it, "b",
// sits in front of "c".
func TestTextRestoreKeepsPieceOrder(t *testing.T) {
	s, a, b := textPair(t, "ab")
	textEdit(t, a, 2, 2, "xd")
	textEdit(t, a, 2, 2, "c")
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, "abcxd", textString(t, b))

	textEdit(t, a, 2, 4, "") // "cx"
	require.NoError(t, s.syncAll(2, false, a, b))
	textEdit(t, b, 1, 3, "") // "bd"
	require.NoError(t, s.syncAll(2, false, a, b))
	require.NoError(t, a.doc.Undo())
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, "acx", textString(t, a))

	require.Equal(t, 2, a.doc.GarbageCollect(a.doc.VersionVector()))
	require.NoError(t, b.doc.Undo())
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, "abcxd", textString(t, b))
	require.Equal(t, "abcxd", textString(t, a))
}

// TestTextRestoreKeepsSideOfRemovedNeighbour: "X" was typed right before or
// right after "b", and is removed when "b" comes back. A replica that purged
// "b" but still holds "X" cannot tell the two apart from its own nodes, so the
// undo has to name "X" when "X" comes first. It shows once "X" comes back too.
func TestTextRestoreKeepsSideOfRemovedNeighbour(t *testing.T) {
	for _, tc := range []struct {
		name     string
		at       int
		from, to int
		want     string
	}{
		{"before", 1, 2, 3, "aXbc"},
		{"after", 2, 1, 2, "abXc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, b := textPair(t, "abc")
			textEdit(t, a, tc.at, tc.at, "X")
			require.NoError(t, s.syncAll(2, false, a, b))
			textEdit(t, b, tc.from, tc.to, "") // "b"
			require.NoError(t, s.syncAll(2, false, a, b))
			require.Equal(t, "aXc", textString(t, a))
			require.Equal(t, 1, a.doc.GarbageCollect(a.doc.VersionVector()))

			textEdit(t, a, 1, 2, "") // "X"
			require.NoError(t, s.syncAll(1, false, a, b))
			require.NoError(t, b.doc.Undo())
			require.NoError(t, s.syncAll(2, false, a, b))
			require.Equal(t, "abc", textString(t, a))
			require.Equal(t, "abc", textString(t, b))

			require.NoError(t, a.doc.Undo())
			require.NoError(t, s.syncAll(2, false, a, b))
			require.Equal(t, tc.want, textString(t, b))
			require.Equal(t, tc.want, textString(t, a))
		})
	}
}

// TestTextRestoreUnderDisableGC: the vector of a client attached with
// DisableGC names only that client, so it says nothing about which nodes of
// others the undo had seen. "P" comes back in front of "N", which was typed
// after it, and not behind it as if "N" were concurrent with the undo.
func TestTextRestoreUnderDisableGC(t *testing.T) {
	s, a, b := textPair(t, "L")
	attachWithDisableGC(s, a)
	textEdit(t, a, 1, 1, "P")
	require.NoError(t, s.syncAll(2, false, a, b))
	textEdit(t, b, 2, 2, "N")
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, "LPN", textString(t, a))

	textEdit(t, a, 1, 2, "") // "P"
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, 1, b.doc.GarbageCollect(b.doc.VersionVector()))

	require.NoError(t, a.doc.Undo())
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, "LPN", textString(t, a))
	require.Equal(t, "LPN", textString(t, b))
}

// TestTextRestoreUnderDisableGCSkipsLaterInsert: a node that is not older than
// the undo by the clock cannot have been seen by it, whatever the vector says.
// "N" was typed after "L" while the undo was under way, and goes in front of
// "P" where "P" is still held, so it does where "P" was purged.
func TestTextRestoreUnderDisableGCSkipsLaterInsert(t *testing.T) {
	s, a, b := textPair(t, "L")
	attachWithDisableGC(s, a)
	textEdit(t, a, 1, 1, "P")
	textEdit(t, a, 1, 2, "") // "P"
	require.NoError(t, s.syncAll(2, false, a, b))
	require.Equal(t, 1, b.doc.GarbageCollect(b.doc.VersionVector()))

	require.NoError(t, a.doc.Undo())
	for range 5 { // moves b's clock past the undo
		textEdit(t, b, 0, 0, "x")
	}
	textEdit(t, b, 6, 6, "N")
	require.NoError(t, s.syncAll(2, false, b, a))
	require.Equal(t, "xxxxxLNP", textString(t, a))
	require.Equal(t, "xxxxxLNP", textString(t, b))
}

// TestTextRestoreOfPiecesIsNotQuadratic: a peer that purged an insertion of
// many pieces recreates them one by one. Each one used to walk the same dead
// nodes behind the run, so applying the undo cost pieces x dead nodes, about
// 50 times the control, which has no dead nodes. Now it costs about the same.
func TestTextRestoreOfPiecesIsNotQuadratic(t *testing.T) {
	const pieces, dead = 2000, 4000
	for _, tc := range []struct {
		name string
		tail string // what is left of the insertion behind the dead nodes
	}{
		{"whole insertion", ""},
		{"surviving end", "z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(dead int) gotime.Duration {
				s, issuer, peer := textPair(t, "ab")
				update := func(f func(*json.Text)) {
					require.NoError(t, issuer.doc.Update(func(r *json.Object, _ *presence.Presence) error {
						f(r.GetText("t"))
						return nil
					}))
				}
				update(func(text *json.Text) {
					text.Edit(1, 1, strings.Repeat("x", pieces)+tc.tail)
					for i := range pieces {
						text.Style(1+i, 2+i, map[string]string{"k": strconv.Itoa(i)})
					}
				})
				update(func(text *json.Text) {
					for range dead {
						text.Edit(1+pieces, 1+pieces, "y")
					}
				})
				update(func(text *json.Text) { text.Edit(1, 1+pieces, "") })
				require.NoError(t, s.syncAll(2, false, issuer, peer))
				require.Equal(t, pieces, peer.doc.GarbageCollect(peer.doc.VersionVector()))
				if dead > 0 {
					textEdit(t, peer, 1, 1+dead, "")
					require.NoError(t, s.syncAll(1, false, peer, issuer))
				}
				require.NoError(t, issuer.doc.Undo())
				require.NoError(t, s.sync(issuer, false))

				request := s.request(peer)
				start := gotime.Now()
				require.NoError(t, s.reply(request, false))
				elapsed := gotime.Since(start)
				require.Equal(t, textString(t, issuer), textString(t, peer))
				require.Len(t, textString(t, peer), pieces+2+len(tc.tail))
				return elapsed
			}
			best := func(dead int) gotime.Duration {
				return min(run(dead), run(dead), run(dead))
			}

			control, withDead := best(0), best(dead)
			t.Logf("control %v, with dead nodes %v", control, withDead)
			require.Less(t, withDead, 10*control)
		})
	}
}
