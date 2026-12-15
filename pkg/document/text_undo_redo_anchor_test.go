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

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/test/helper"
)

// TestTextRedoAfterRestoreKeepsHistoryPosition checks that a redo built from
// an undo that revived text does not inherit the node-relative anchor the
// issuer writes on the outgoing restore. Stacked entries are reconciled
// against remote edits as offsets from the head, so an inherited anchor was
// shifted by the remote deletion as if it were one, and the redo recreated
// the purged insertion in the middle of a node: the issuer ended with
// "lXloc" while the peer, still holding the tombstone, had "lloXc".
func TestTextRedoAfterRestoreKeepsHistoryPosition(t *testing.T) {
	for _, gc := range []bool{false, true} {
		name := "gc off"
		if gc {
			name = "gc on"
		}
		t.Run(name, func(t *testing.T) {
			d1 := document.New(helper.TestKey(t))
			d2 := document.New(helper.TestKey(t))
			a1, err := time.ActorIDFromHex("000000000000000000000001")
			require.NoError(t, err)
			a2, err := time.ActorIDFromHex("000000000000000000000002")
			require.NoError(t, err)
			d1.SetActor(a1)
			d2.SetActor(a2)

			edit := func(d *document.Document, f func(*json.Text)) {
				require.NoError(t, d.Update(func(r *json.Object, p *presence.Presence) error {
					f(r.GetText("t"))
					return nil
				}))
			}
			text := func(d *document.Document) string {
				return d.Root().GetText("t").String()
			}

			require.NoError(t, d1.Update(func(r *json.Object, p *presence.Presence) error {
				r.SetNewText("t").Edit(0, 0, "hellobc")
				return nil
			}))
			crossSync(t, d1, d2)

			// d1 replaces "b" with "X", then undoes it: "X" is removed again
			// and "b" revived.
			edit(d1, func(tx *json.Text) { tx.Edit(5, 6, "X") })
			crossSync(t, d1, d2)
			require.NoError(t, d1.Undo())
			crossSync(t, d1, d2)
			require.Equal(t, "hellobc", text(d1))
			require.Equal(t, "hellobc", text(d2))

			// d1 purges the tombstone of "X"; d2 still holds it.
			if gc {
				d1.GarbageCollect(helper.MaxVersionVector(d1.ActorID(), d2.ActorID()))
			}

			// A remote deletion in front of the redo's position.
			edit(d2, func(tx *json.Text) { tx.Edit(0, 2, "") })
			crossSync(t, d1, d2)

			require.NoError(t, d1.Redo())
			crossSync(t, d1, d2)
			require.Equal(t, "lloXc", text(d1))
			require.Equal(t, "lloXc", text(d2))
			require.Equal(t, d2.Marshal(), d1.Marshal())
		})
	}
}
