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

package change_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/pkg/document/change"
)

func TestValidateEvents(t *testing.T) {
	valid := change.Event{Type: "comment.mention", Payload: `{"threadId":"t1"}`}

	t.Run("no events are valid", func(t *testing.T) {
		assert.NoError(t, change.ValidateEvents(nil))
	})

	t.Run("events within the limits are valid", func(t *testing.T) {
		events := make([]change.Event, change.MaxEventsPerChange)
		for i := range events {
			events[i] = valid
		}
		events[0] = change.Event{Type: "a", Payload: "1"}
		events[1] = change.Event{
			Type:    "0_a-b.c" + strings.Repeat("x", change.MaxEventTypeLen-7),
			Payload: `"` + strings.Repeat("x", change.MaxEventPayloadSize-2) + `"`,
		}
		assert.NoError(t, change.ValidateEvents(events))
	})

	t.Run("more than the maximum events are invalid", func(t *testing.T) {
		events := make([]change.Event, change.MaxEventsPerChange+1)
		for i := range events {
			events[i] = valid
		}
		assert.ErrorIs(t, change.ValidateEvents(events), change.ErrInvalidChangeEvent)
	})

	t.Run("an invalid type is invalid", func(t *testing.T) {
		for _, typ := range []string{
			"",
			strings.Repeat("a", change.MaxEventTypeLen+1),
			"Comment",
			".mention",
			"-mention",
			"comment mention",
			"comment/mention",
			"멘션",
		} {
			err := change.ValidateEvents([]change.Event{{Type: typ, Payload: "{}"}})
			assert.ErrorIs(t, err, change.ErrInvalidChangeEvent, typ)
		}
	})

	t.Run("an invalid payload is invalid", func(t *testing.T) {
		for _, payload := range []string{
			"",
			"{",
			"undefined",
			"\"\xff\"",
			`"` + strings.Repeat("x", change.MaxEventPayloadSize-1) + `"`,
		} {
			err := change.ValidateEvents([]change.Event{{Type: "a", Payload: payload}})
			assert.ErrorIs(t, err, change.ErrInvalidChangeEvent, payload)
		}
	})

	t.Run("the payload limit counts UTF-8 bytes", func(t *testing.T) {
		// 1366 three-byte runes and two quotes: 1368 characters, 4100 bytes.
		payload := `"` + strings.Repeat("가", 1366) + `"`
		err := change.ValidateEvents([]change.Event{{Type: "a", Payload: payload}})
		assert.ErrorIs(t, err, change.ErrInvalidChangeEvent)
	})
}
