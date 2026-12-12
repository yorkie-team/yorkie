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
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/admin"
	"github.com/yorkie-team/yorkie/api/types"
)

func TestChangesCommand(t *testing.T) {
	t.Run("format operation counts sorted by type", func(t *testing.T) {
		assert.Equal(t, "", formatOperationCounts(nil))
		assert.Equal(t, "edit:3 set:1", formatOperationCounts(map[string]int32{
			"set":  1,
			"edit": 3,
		}))
	})

	t.Run("format client key", func(t *testing.T) {
		assert.Equal(t, "agent:a", formatClientKey(&types.ChangeDigest{ClientKey: "agent:a"}))
		assert.Equal(t, "system", formatClientKey(&types.ChangeDigest{System: true}))
		assert.Equal(t, "system (compacted)", formatClientKey(&types.ChangeDigest{
			System:        true,
			CompactedBase: true,
		}))
	})

	t.Run("parse actor flags", func(t *testing.T) {
		hexID := "0123456789abcdef01234567"
		flags := &changesFlags{actors: []string{hexID}, clientKeys: []string{"agent:a"}}
		opts, err := flags.toOptions(false)
		require.NoError(t, err)
		require.Len(t, opts.ActorIDs, 1)
		assert.Equal(t, hexID, opts.ActorIDs[0].String())
		assert.Equal(t, []string{"agent:a"}, opts.ClientKeys)
		assert.Nil(t, opts.ExpectedEpoch)

		flags.actors = []string{"not-hex"}
		_, err = flags.toOptions(false)
		assert.ErrorContains(t, err, `invalid --actor "not-hex"`)
	})

	t.Run("send epoch only when set", func(t *testing.T) {
		flags := &changesFlags{}
		opts, err := flags.toOptions(true)
		require.NoError(t, err)
		require.NotNil(t, opts.ExpectedEpoch)
		assert.Equal(t, int64(0), *opts.ExpectedEpoch)
	})

	t.Run("print table with history footer", func(t *testing.T) {
		cmd := newChangesCommand()
		buf := &bytes.Buffer{}
		cmd.SetOut(buf)
		page := &admin.ChangeDigestPage{
			Digests: []*types.ChangeDigest{{
				ServerSeq:       121,
				ClientKey:       "agent:a",
				Message:         "summarize",
				OperationCounts: map[string]int32{"edit": 2},
			}},
			History: types.HistoryRange{Epoch: 3, LastSeq: 130},
			NextSeq: 122,
		}
		require.NoError(t, printChangeDigests(cmd, "", page))
		assert.Contains(t, buf.String(), "edit:2")
		assert.Contains(t, buf.String(), "epoch: 3, last seq: 130, next seq: 122")

		buf.Reset()
		require.NoError(t, printChangeDigests(cmd, "json", page))
		assert.Contains(t, buf.String(), `"next_seq": 122`)
		assert.Contains(t, buf.String(), `"actor_id": "000000000000000000000000"`)
	})
}
