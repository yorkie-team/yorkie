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

package document

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// TestHistoryForwardPrunedOutsideCollection pins that forwarding records do
// not outlive the stacked anchors that name them when nothing is collected:
// a replay drops the records its own anchors no longer need, and clearing the
// stacks drops the rest.
func TestHistoryForwardPrunedOutsideCollection(t *testing.T) {
	update := func(d *Document, fn func(arr *json.Array)) {
		require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
			fn(r.GetArray("arr"))
			return nil
		}))
	}
	d := New("history-forward-prune")
	peer := New("history-forward-prune")
	peer.SetActor(time.ActorID{1})
	require.NoError(t, peer.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewArray("arr").AddString("P", "K", "e2", "A", "e1", "Q")
		return nil
	}))
	pack := peer.CreateChangePack()
	require.NoError(t, d.ApplyChangePack(
		change.NewPack(d.Key(), change.NewCheckpoint(1, 0), pack.Changes, nil, nil),
	))

	// The undos anchor e2 on K and e1 on A, which the peer then removes.
	// Once sent, K..e1 is a dead run a peer may collect, so restoring e1
	// resolves A and walks back over e2 and K to P, recording all three.
	// Only K is still named afterwards.
	var k, e2, a string
	update(d, func(arr *json.Array) {
		k, e2, a = arr.Get(1).CreatedAt().Key(), arr.Get(2).CreatedAt().Key(), arr.Get(3).CreatedAt().Key()
		arr.Delete(2)
	})
	update(d, func(arr *json.Array) { arr.Delete(3) })
	update(peer, func(arr *json.Array) { arr.Delete(1) })
	update(peer, func(arr *json.Array) { arr.Delete(2) })
	pack = peer.CreateChangePack()
	require.NoError(t, d.ApplyChangePack(
		change.NewPack(d.Key(), change.NewCheckpoint(2, 0), pack.Changes[1:], nil, nil),
	))
	require.Equal(t, `{"arr":["P","Q"]}`, d.Marshal())
	d.CreateChangePack()

	require.NoError(t, d.Undo())
	assert.Equal(t, `{"arr":["P","e1","Q"]}`, d.Marshal())
	assert.Contains(t, d.history.forward, k)
	assert.NotContains(t, d.history.forward, e2)
	assert.NotContains(t, d.history.forward, a)

	require.NoError(t, d.ClearHistory())
	assert.Empty(t, d.history.forward)
}
