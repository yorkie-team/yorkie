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

package mongo

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/server/backend/database"
)

func newTestProjectInfo(id types.ID, publicKey, secretKey string) *database.ProjectInfo {
	return &database.ProjectInfo{
		ID:        id,
		Name:      "project-" + id.String(),
		PublicKey: publicKey,
		SecretKey: secretKey,
	}
}

func syncMapHas(m *sync.Map, key string) bool {
	_, ok := m.Load(key)
	return ok
}

func TestProjectCache(t *testing.T) {
	const id = types.ID("000000000000000000000001")

	t.Run("re-adding a project with rotated keys drops the old keys", func(t *testing.T) {
		pc, err := NewProjectCache(16, time.Minute)
		require.NoError(t, err)

		pc.Add(newTestProjectInfo(id, "old-public", "old-secret"))
		pc.Add(newTestProjectInfo(id, "new-public", "new-secret"))

		// Add itself drops the old keys' index entries.
		assert.False(t, syncMapHas(&pc.secretKeyToID, "old-secret"))
		assert.False(t, syncMapHas(&pc.apiKeyToID, "old-public"))

		_, ok := pc.GetBySecretKey("old-secret")
		assert.False(t, ok, "revoked secret key must not resolve")
		_, ok = pc.GetByAPIKey("old-public")
		assert.False(t, ok, "revoked public key must not resolve")

		info, ok := pc.GetBySecretKey("new-secret")
		require.True(t, ok)
		assert.Equal(t, "new-secret", info.SecretKey)
		info, ok = pc.GetByAPIKey("new-public")
		require.True(t, ok)
		assert.Equal(t, "new-public", info.PublicKey)
	})

	t.Run("a stale index entry is a miss and is cleaned up", func(t *testing.T) {
		pc, err := NewProjectCache(16, time.Minute)
		require.NoError(t, err)

		// Simulate an index entry orphaned by a race: it points at an ID
		// whose cached entry now carries different keys.
		pc.Add(newTestProjectInfo(id, "new-public", "new-secret"))
		pc.secretKeyToID.Store("old-secret", id)
		pc.apiKeyToID.Store("old-public", id)

		_, ok := pc.GetBySecretKey("old-secret")
		assert.False(t, ok)
		_, ok = pc.GetByAPIKey("old-public")
		assert.False(t, ok)

		assert.False(t, syncMapHas(&pc.secretKeyToID, "old-secret"))
		assert.False(t, syncMapHas(&pc.apiKeyToID, "old-public"))

		_, ok = pc.GetBySecretKey("new-secret")
		assert.True(t, ok)
		_, ok = pc.GetByAPIKey("new-public")
		assert.True(t, ok)
	})

	t.Run("re-adding a project with the same keys keeps them", func(t *testing.T) {
		pc, err := NewProjectCache(16, time.Minute)
		require.NoError(t, err)

		pc.Add(newTestProjectInfo(id, "public", "secret"))
		pc.Add(newTestProjectInfo(id, "public", "secret"))

		_, ok := pc.GetBySecretKey("secret")
		assert.True(t, ok)
		_, ok = pc.GetByAPIKey("public")
		assert.True(t, ok)
	})

	t.Run("eviction clears the evicted project's keys", func(t *testing.T) {
		pc, err := NewProjectCache(1, time.Minute)
		require.NoError(t, err)

		const other = types.ID("000000000000000000000002")
		pc.Add(newTestProjectInfo(id, "public-1", "secret-1"))
		pc.Add(newTestProjectInfo(other, "public-2", "secret-2"))

		assert.False(t, syncMapHas(&pc.secretKeyToID, "secret-1"))
		assert.False(t, syncMapHas(&pc.apiKeyToID, "public-1"))
		_, ok := pc.GetBySecretKey("secret-1")
		assert.False(t, ok)

		info, ok := pc.GetBySecretKey("secret-2")
		require.True(t, ok)
		assert.Equal(t, other, info.ID)
	})

	t.Run("remove clears the current keys", func(t *testing.T) {
		pc, err := NewProjectCache(16, time.Minute)
		require.NoError(t, err)

		pc.Add(newTestProjectInfo(id, "old-public", "old-secret"))
		pc.Add(newTestProjectInfo(id, "new-public", "new-secret"))
		pc.Remove(id)

		for _, key := range []string{"old-secret", "new-secret"} {
			_, ok := pc.GetBySecretKey(key)
			assert.False(t, ok, key)
		}
		for _, key := range []string{"old-public", "new-public"} {
			_, ok := pc.GetByAPIKey(key)
			assert.False(t, ok, key)
		}
	})
}
