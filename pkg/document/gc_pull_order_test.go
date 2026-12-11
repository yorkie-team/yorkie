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

// I3 modelled at the document level: a pull must not return a vector that
// covers a change the reply omits. This test models the ordering with a
// vector-first read. The server keeps main's read order (pullPack reads the
// changes, then UpdateMinVersionVector) and instead appends the changes stored
// after the reply's checkpoint; server/packs/pull_vector_test.go covers that
// production path.

package document_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// TestGCPullReadsMinVVBeforeChanges covers I3 on the server. B inserts "z"
// after "c" while its request is in flight, before it sees A remove "c", so
// "z" may name "c". C's PushPull then overlaps B's next one, which pushes "z"
// and stores a row that covers the removal.
//
// If C's pull reads the changes before it computes minVV (pullPack on main:
// preparePack, then UpdateMinVersionVector), C gets a vector that counts B's
// new row without "z", purges "c", and cannot apply "z" on its next pull.
// Computing minVV first means any row it counts was stored after that
// client's pushes reached the log, so the read includes them. advServer's
// request uses that order as a model; the server reaches the same guarantee
// by appending later changes, see server/packs/pull_vector_test.go.
func TestGCPullReadsMinVVBeforeChanges(t *testing.T) {
	scenario := func(t *testing.T, gc, minVVFirst bool) error {
		srv := newAdvServer()
		cs := newAdvClients(t, 3)
		a, b, c := cs[0], cs[1], cs[2]

		if err := seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("a", "b", "c") }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, a, b, c); err != nil {
			return err
		}
		if err := seenUpdate(a, func(r *json.Object) { r.GetArray("arr").Delete(2) }); err != nil {
			return err
		}
		if err := srv.sync(a, gc); err != nil {
			return err
		}

		// B's request carries the removal back; B's user inserts before the
		// reply lands.
		rb := srv.request(b)
		if err := seenUpdate(b, func(r *json.Object) { r.GetArray("arr").InsertStringAfter(2, "z") }); err != nil {
			return err
		}
		if err := srv.reply(rb, gc); err != nil {
			return err
		}
		for _, x := range []*advClient{c, c, a} {
			if err := srv.sync(x, gc); err != nil {
				return err
			}
		}

		// C's PushPull overlaps B's.
		rc := srv.push(c)
		if minVVFirst {
			srv.updateMinVV(rc)
		} else {
			srv.read(rc)
		}
		if err := srv.sync(b, gc); err != nil {
			return err
		}
		if minVVFirst {
			srv.read(rc)
		} else {
			srv.updateMinVV(rc)
		}
		if err := srv.reply(rc, gc); err != nil {
			return err
		}

		if err := srv.syncAll(3, gc, a, b, c); err != nil {
			return err
		}
		require.Equal(t, `{"arr":["a","b","z"]}`, a.doc.Marshal())
		return seenConverged(a, b, c)
	}

	t.Run("minVV before changes", func(t *testing.T) {
		require.NoError(t, scenario(t, false, true), "control")
		require.NoError(t, scenario(t, true, true))
	})
	t.Run("changes before minVV", func(t *testing.T) {
		// Documents why the order matters. If this starts passing, a purged
		// anchor resolves on its own and the order no longer matters; revisit
		// the test instead of deleting the assertion.
		require.NoError(t, scenario(t, false, false), "control")
		require.Error(t, scenario(t, true, false))
	})
}
