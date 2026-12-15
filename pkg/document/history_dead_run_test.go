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
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// TestHistoryReplayDeadRunOrder pins that two undos anchored on different
// slots of one dead run restore their elements in the order they had. B
// builds [P, K, e2, A, e1, Q]; A removes e2, then e1; B removes K and A. A's
// undos anchor e1 on A and e2 on K. Once A has built a pack, every slot of
// K..e1 is one a peer may collect, so both anchors resolve to P. The first
// undo places e1 after P; the second, anchored on K, stands in front of A
// and must land in front of e1, as it does when A has sent nothing.
func TestHistoryReplayDeadRunOrder(t *testing.T) {
	// e1First removes e1 before e2, so the undo anchored on K runs first and
	// the one anchored on A must land behind what it placed.
	run := func(t *testing.T, sent, e1First bool) string {
		ida, err := time.ActorIDFromHex("000000000000000000000001")
		require.NoError(t, err)
		idb, err := time.ActorIDFromHex("000000000000000000000002")
		require.NoError(t, err)
		a := document.New("history-dead-run")
		a.SetActor(ida)
		b := document.New("history-dead-run")
		b.SetActor(idb)

		historyAnchorInit(t, b, "P", "K", "e2", "A", "e1", "Q")
		pack := b.CreateChangePack()
		require.NoError(t, a.ApplyChangePack(
			change.NewPack(a.Key(), change.NewCheckpoint(1, 0), pack.Changes, nil, nil),
		))

		if e1First {
			historyAnchorUpdate(t, a, func(arr *json.Array) { arr.Delete(4) }) // e1
			historyAnchorUpdate(t, a, func(arr *json.Array) { arr.Delete(2) }) // e2
		} else {
			historyAnchorUpdate(t, a, func(arr *json.Array) { arr.Delete(2) }) // e2
			historyAnchorUpdate(t, a, func(arr *json.Array) { arr.Delete(3) }) // e1
		}
		historyAnchorUpdate(t, b, func(arr *json.Array) { arr.Delete(1) }) // K
		historyAnchorUpdate(t, b, func(arr *json.Array) { arr.Delete(2) }) // A
		pack = b.CreateChangePack()
		require.NoError(t, a.ApplyChangePack(
			change.NewPack(a.Key(), change.NewCheckpoint(2, 0), pack.Changes[1:], nil, nil),
		))
		require.Equal(t, `{"arr":["P","Q"]}`, a.Marshal())

		if sent {
			a.CreateChangePack()
		}
		require.NoError(t, a.Undo())
		require.NoError(t, a.Undo())
		return a.Marshal()
	}

	for _, e1First := range []bool{false, true} {
		for _, sent := range []bool{false, true} {
			assert.Equal(t, `{"arr":["P","e2","e1","Q"]}`, run(t, sent, e1First),
				"sent=%v e1First=%v", sent, e1First)
		}
	}
}

func historyAnchorInit(t *testing.T, d *document.Document, values ...string) {
	t.Helper()
	require.NoError(t, d.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewArray("arr").AddString(values...)
		return nil
	}))
}
