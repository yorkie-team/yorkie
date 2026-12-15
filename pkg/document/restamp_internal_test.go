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

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

func TestRestampHistory(t *testing.T) {
	at := func(lamport int64) *time.Ticket { return time.NewTicket(lamport, 1, time.InitialActorID) }
	to := func(lamport int64) *time.Ticket { return at(lamport).SetActorID(time.ActorID{1}) }
	s := &crdt.Restamps{
		Executed: map[string]*time.Ticket{at(5).Key(): to(5), at(6).Key(): to(6)},
		Moves:    map[string]*time.Ticket{at(5).Key(): to(5), at(6).Key(): to(6)},
	}

	t.Run("forwarding records follow the slots", func(t *testing.T) {
		h := NewHistory()
		h.forward = crdt.SlotForwarding{at(5).Key(): at(6), at(7).Key(): nil}
		h.restamp(s, New("d").doc.root)
		assert.Equal(t, crdt.SlotForwarding{to(5).Key(): to(6), at(7).Key(): nil}, h.forward)
	})

	t.Run("an anchor that is an element keeps its ticket", func(t *testing.T) {
		doc := New("d")
		require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewArray("arr").AddString("a")
			return nil
		}))
		arr := doc.doc.root.Object().Get("arr").(*crdt.Array)
		elem := arr.Elements()[0].CreatedAt()
		s := &crdt.Restamps{
			Moves: map[string]*time.Ticket{elem.Key(): elem.SetActorID(time.ActorID{1}), at(9).Key(): to(9)},
		}

		onElem := operations.NewMove(arr.CreatedAt(), elem, at(8), at(10))
		restampOperation(onElem, s, doc.doc.root)
		assert.Equal(t, elem.Key(), onElem.PrevCreatedAt().Key())

		onSlot := operations.NewMove(arr.CreatedAt(), at(9), at(8), at(10))
		restampOperation(onSlot, s, doc.doc.root)
		assert.Equal(t, to(9).Key(), onSlot.PrevCreatedAt().Key())
	})
}
