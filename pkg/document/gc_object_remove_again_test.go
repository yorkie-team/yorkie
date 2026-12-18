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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// removeAgainWindow leaves A's removal of `o.z` collected on B and seen, but
// not yet collected, on A: B has reported a vector that covers the removal,
// and no reply has handed A one yet.
func removeAgainWindow(t *testing.T) (*advServer, *advClient, *advClient, *time.Ticket, *time.Ticket) {
	t.Helper()
	srv := newAdvServer()
	cs := newAdvClients(t, 2)
	a, b := cs[0], cs[1]

	require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewObject("o").SetInteger("z", 1)
		return nil
	}))
	require.NoError(t, srv.syncAll(1, true, a, b))
	o := a.doc.Root().GetObject("o")
	oCreatedAt, zCreatedAt := o.CreatedAt(), o.Get("z").CreatedAt()

	require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetObject("o").Delete("z")
		return nil
	}))
	require.NoError(t, srv.sync(a, true))
	require.NoError(t, srv.syncAll(2, true, b))
	require.Equal(t, 1, a.doc.GarbageLen(), "A holds the tombstone")
	require.Equal(t, 0, b.doc.GarbageLen(), "B collected the tombstone")

	return srv, a, b, oCreatedAt, zCreatedAt
}

// TestRemoveAgainOfCollectedMember pins that deleting an object key a second
// time, after a peer collected the first removal, cannot wedge that peer.
func TestRemoveAgainOfCollectedMember(t *testing.T) {
	// Go never names a removed key again: Object.Delete asks Has first.
	t.Run("producer emits no removal for a removed key", func(t *testing.T) {
		srv, a, b, _, _ := removeAgainWindow(t)

		require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			o := r.GetObject("o")
			assert.Nil(t, o.Delete("z"))
			o.SetInteger("x", 1)
			return nil
		}))
		changes := a.doc.CreateChangePack().Changes
		require.Len(t, changes, 1)
		require.Len(t, changes[0].Operations(), 1)
		assert.IsType(t, &operations.Set{}, changes[0].Operations()[0])

		require.NoError(t, srv.syncAll(3, true, a, b))
		assert.Equal(t, `{"o":{"x":1}}`, a.doc.Marshal())
		assert.Equal(t, `{"o":{"x":1}}`, b.doc.Marshal())
	})

	// JS clients up to v0.7.33 named it again, and their changes stay on the
	// servers: every replica, and the server's replay, must take them.
	t.Run("an older client's removal of a collected member is a no-op", func(t *testing.T) {
		srv, a, b, oCreatedAt, zCreatedAt := removeAgainWindow(t)

		require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			r.GetObject("o").SetInteger("x", 1)
			return nil
		}))
		r := srv.request(a)
		last := len(srv.log) - 1
		stored := srv.log[last]
		srv.log[last] = change.New(stored.ID(), stored.Message(), append(
			[]operations.Operation{operations.NewRemove(
				oCreatedAt, zCreatedAt, stored.ID().NewTimeTicket(0),
			)},
			stored.Operations()...,
		), stored.PresenceChange())
		require.NoError(t, srv.reply(r, true))

		// The server replays stored changes into a cached document it may
		// have collected (OpSourceReplay), and into an uncollected one for
		// snapshots.
		collected := document.NewInternalDocument("adv-doc")
		require.NoError(t, collected.ApplyChangePack(change.NewPack(
			"adv-doc", change.InitialCheckpoint, srv.log[:last], nil, nil,
		), true))
		_, err := collected.GarbageCollect(srv.minVV())
		require.NoError(t, err)
		require.Equal(t, 0, collected.GarbageLen())
		require.NoError(t, collected.ApplyChangePack(change.NewPack(
			"adv-doc", change.InitialCheckpoint, srv.log[last:], nil, nil,
		), true))
		assert.Equal(t, `{"o":{"x":1}}`, collected.Marshal())

		uncollected := document.NewInternalDocument("adv-doc")
		require.NoError(t, uncollected.ApplyChangePack(change.NewPack(
			"adv-doc", change.InitialCheckpoint, srv.log, nil, nil,
		), true))
		assert.Equal(t, `{"o":{"x":1}}`, uncollected.Marshal())

		require.NoError(t, srv.sync(b, true), "B collected z before the removal arrived")
		require.NoError(t, srv.syncAll(3, true, a, b))
		assert.Equal(t, `{"o":{"x":1}}`, a.doc.Marshal())
		assert.Equal(t, `{"o":{"x":1}}`, b.doc.Marshal())
		assert.Equal(t, 0, a.doc.GarbageLen())
	})
}
