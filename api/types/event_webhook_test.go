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

package types_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
)

func TestIsValidEventType(t *testing.T) {
	assert.True(t, types.IsValidEventType(string(types.DocRootChanged)))
	assert.True(t, types.IsValidEventType(string(types.DocChangeEvent)))
	assert.False(t, types.IsValidEventType("DocChanged"))
	assert.False(t, types.IsValidEventType(""))
}

func TestNewChangeEventRequestBody(t *testing.T) {
	decode := func(t *testing.T, body []byte) map[string]any {
		var m map[string]any
		require.NoError(t, json.Unmarshal(body, &m))
		return m
	}

	t.Run("the body keeps the event webhook shape and embeds the payload", func(t *testing.T) {
		body, err := types.NewChangeEventRequestBody(
			"doc-1", 123, 7, "0123456789abcdef01234567", "user:42",
			1, "comment.mention", `{"threadId":"t1","recipientUserIds":[1,2]}`,
		)
		require.NoError(t, err)

		m := decode(t, body)
		assert.Equal(t, "DocumentChangeEvent", m["type"])
		attrs := m["attributes"].(map[string]any)
		assert.Equal(t, "doc-1", attrs["key"])
		assert.NotEmpty(t, attrs["issuedAt"])
		assert.Equal(t, "doc-1:0123456789abcdef01234567:7:1", attrs["id"])
		assert.Equal(t, float64(123), attrs["serverSeq"])
		assert.Equal(t, float64(7), attrs["clientSeq"])
		assert.Equal(t, "0123456789abcdef01234567", attrs["actor"])
		assert.Equal(t, "user:42", attrs["subject"])
		assert.Equal(t, map[string]any{
			"type": "comment.mention",
			"payload": map[string]any{
				"threadId":         "t1",
				"recipientUserIds": []any{float64(1), float64(2)},
			},
		}, attrs["event"])

		// A receiver that reads only key and issuedAt keeps working.
		var loose types.EventWebhookRequest
		require.NoError(t, json.Unmarshal(body, &loose))
		assert.Equal(t, types.DocChangeEvent, loose.Type)
		assert.Equal(t, "doc-1", loose.Attributes.Key)
	})

	t.Run("an empty subject is omitted", func(t *testing.T) {
		body, err := types.NewChangeEventRequestBody(
			"doc-1", 1, 1, "0123456789abcdef01234567", "", 0, "a", "null",
		)
		require.NoError(t, err)

		attrs := decode(t, body)["attributes"].(map[string]any)
		_, ok := attrs["subject"]
		assert.False(t, ok)
	})

	t.Run("an invalid payload fails to marshal", func(t *testing.T) {
		_, err := types.NewChangeEventRequestBody(
			"doc-1", 1, 1, "0123456789abcdef01234567", "", 0, "a", "{",
		)
		assert.Error(t, err)
	})
}
