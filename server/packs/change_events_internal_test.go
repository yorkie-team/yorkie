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

package packs

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/logging"
)

// eventPackOf builds a pack of one change per clientSeq from 1 to n; the
// change at each key of events carries those events.
func eventPackOf(actor time.ActorID, n uint32, events map[uint32][]change.Event) *change.Pack {
	var changes []*change.Change
	for seq := uint32(1); seq <= n; seq++ {
		id := change.NewID(seq, 0, int64(seq), actor, time.NewVersionVector())
		c := change.New(id, "", nil, nil)
		c.SetEvents(events[seq])
		changes = append(changes, c)
	}
	return change.NewPack(key.Key("doc"), change.InitialCheckpoint, changes, nil, nil)
}

func TestValidateChangeEvents(t *testing.T) {
	actor := actorOf(t, sessionActorHex)
	invalid := []change.Event{{Type: "Bad", Payload: "{}"}}

	t.Run("a change to be stored with invalid events is refused", func(t *testing.T) {
		pack := eventPackOf(actor, 2, map[uint32][]change.Event{2: invalid})
		err := validateChangeEvents(change.InitialCheckpoint, pack)
		assert.ErrorIs(t, err, change.ErrInvalidChangeEvent)
	})

	t.Run("an already stored change is not checked", func(t *testing.T) {
		pack := eventPackOf(actor, 2, map[uint32][]change.Event{1: invalid})
		assert.NoError(t, validateChangeEvents(change.NewCheckpoint(0, 1), pack))
	})
}

func TestStoredChangeEvents(t *testing.T) {
	actor := actorOf(t, sessionActorHex)
	mention := change.Event{Type: "comment.mention", Payload: `{"n":1}`}
	reply := change.Event{Type: "comment.reply", Payload: `{"n":2}`}
	resolved := change.Event{Type: "thread.resolved", Payload: `{"n":3}`}
	pack := eventPackOf(actor, 3, map[uint32][]change.Event{
		1: {mention},
		3: {reply, resolved},
	})
	stored := func(clientSeq uint32, serverSeq int64) *database.ChangeInfo {
		return &database.ChangeInfo{
			ClientSeq: clientSeq,
			ServerSeq: serverSeq,
			ActorID:   types.IDFromActorID(actor),
		}
	}

	t.Run("only the events of stored changes are returned, in order", func(t *testing.T) {
		// clientSeq 1 was dropped as already pushed; 2 has no events.
		got, dropped := storedChangeEvents(pack, []*database.ChangeInfo{stored(2, 10), stored(3, 11)})
		assert.Zero(t, dropped)
		assert.Equal(t, []changeEvent{
			{serverSeq: 11, clientSeq: 3, actor: sessionActorHex, index: 0, event: reply},
			{serverSeq: 11, clientSeq: 3, actor: sessionActorHex, index: 1, event: resolved},
		}, got)
	})

	t.Run("nothing stored delivers nothing", func(t *testing.T) {
		got, dropped := storedChangeEvents(pack, nil)
		assert.Empty(t, got)
		assert.Zero(t, dropped)
	})

	t.Run("events beyond the per-push cap are dropped and counted", func(t *testing.T) {
		const changes = 11
		full := make([]change.Event, change.MaxEventsPerChange)
		for i := range full {
			full[i] = mention
		}
		events := make(map[uint32][]change.Event)
		var pushed []*database.ChangeInfo
		for seq := uint32(1); seq <= changes; seq++ {
			events[seq] = full
			pushed = append(pushed, stored(seq, int64(seq)))
		}

		got, dropped := storedChangeEvents(eventPackOf(actor, changes, events), pushed)
		require.Len(t, got, MaxChangeEventsPerPush)
		assert.Equal(t, changes*change.MaxEventsPerChange-MaxChangeEventsPerPush, dropped)
		last := got[len(got)-1]
		assert.Equal(t, uint32(10), last.clientSeq)
		assert.Equal(t, change.MaxEventsPerChange-1, last.index)
	})
}

func TestDeliverChangeEvents(t *testing.T) {
	ctx := logging.With(context.Background(), logging.DefaultLogger())
	pending := make([]changeEvent, 5)
	for i := range pending {
		pending[i] = changeEvent{clientSeq: 1, index: i}
	}

	t.Run("a healthy batch is sent in order", func(t *testing.T) {
		var sent []int
		undelivered := deliverChangeEvents(ctx, "doc", pending, func(_ context.Context, p changeEvent) error {
			sent = append(sent, p.index)
			return nil
		})
		assert.Zero(t, undelivered)
		assert.Equal(t, []int{0, 1, 2, 3, 4}, sent)
	})

	t.Run("a failure does not stop the batch, a done context does", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		var sent []int
		undelivered := deliverChangeEvents(ctx, "doc", pending, func(ctx context.Context, p changeEvent) error {
			sent = append(sent, p.index)
			switch p.index {
			case 1:
				return errors.New("receiver failed")
			case 2:
				cancel()
				return ctx.Err()
			}
			return nil
		})
		assert.Equal(t, []int{0, 1, 2}, sent)
		assert.Equal(t, 4, undelivered, "two failed, two never started")
	})

	t.Run("the deadline ends a send stuck in retries", func(t *testing.T) {
		// The deadline is simulated by cancelling once the first send has
		// started, so the test does not depend on how fast that send begins.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		calls := 0
		undelivered := deliverChangeEvents(ctx, "doc", pending, func(ctx context.Context, _ changeEvent) error {
			calls++
			go cancel()
			<-ctx.Done()
			return ctx.Err()
		})
		assert.Equal(t, 1, calls)
		assert.Equal(t, len(pending), undelivered)
	})
}
