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

func TestUpdateWithEvents(t *testing.T) {
	mention := change.Event{Type: "comment.mention", Payload: `{"threadId":"t1"}`}
	set := func(root *json.Object, p *presence.Presence) error {
		root.SetString("k", "v")
		return nil
	}

	t.Run("events ride on the change, by value or by pointer", func(t *testing.T) {
		doc := document.New("d")
		require.NoError(t, doc.Update(set, document.UpdateOptions{Message: "m1", Events: []change.Event{mention}}))
		require.NoError(t, doc.Update(set, &document.UpdateOptions{Message: "m2", Events: []change.Event{mention}}))
		require.NoError(t, doc.Update(set, "plain"))

		changes := doc.CreateChangePack().Changes
		require.Len(t, changes, 3)
		assert.Equal(t, "m1", changes[0].Message())
		assert.Equal(t, []change.Event{mention}, changes[0].Events())
		assert.Equal(t, "m2", changes[1].Message())
		assert.Equal(t, []change.Event{mention}, changes[1].Events())
		assert.Empty(t, changes[2].Events())
	})

	t.Run("the caller's slice is not shared with the change", func(t *testing.T) {
		doc := document.New("d")
		events := []change.Event{mention}
		require.NoError(t, doc.Update(set, document.UpdateOptions{Events: events}))
		events[0].Type = "changed"

		assert.Equal(t, "comment.mention", doc.CreateChangePack().Changes[0].Events()[0].Type)
	})

	t.Run("invalid events are refused before the updater runs", func(t *testing.T) {
		doc := document.New("d")
		called := false
		err := doc.Update(func(root *json.Object, p *presence.Presence) error {
			called = true
			root.SetString("k", "v")
			return nil
		}, &document.UpdateOptions{Events: []change.Event{{Type: "Bad", Payload: "{}"}}})

		assert.ErrorIs(t, err, change.ErrInvalidChangeEvent)
		assert.False(t, called)
		assert.False(t, doc.HasLocalChanges())
		assert.Equal(t, "{}", doc.Marshal())
	})

	t.Run("a re-issue keeps the events", func(t *testing.T) {
		doc := document.New("d")
		require.NoError(t, doc.Update(set, document.UpdateOptions{Events: []change.Event{mention}}))

		actor, err := time.ActorIDFromHex("000000000000000000000001")
		require.NoError(t, err)
		require.NoError(t, doc.SetActorWithOptions(actor, document.WithReissue()))

		changes := doc.CreateChangePack().Changes
		require.Len(t, changes, 1)
		assert.Equal(t, actor, changes[0].ID().ActorID())
		assert.Equal(t, []change.Event{mention}, changes[0].Events())
	})
}
