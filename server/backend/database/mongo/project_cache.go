/*
 * Copyright 2025 The Yorkie Authors. All rights reserved.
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
	"time"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/cache"
	"github.com/yorkie-team/yorkie/server/backend/database"
)

// ProjectCache is a cache for project information with multiple access paths.
// It uses a single LRU cache with ID as the primary key and maintains a
// indices for API key and secret key lookups to minimize memory usage and ensure
// cache consistency.
type ProjectCache struct {
	// Primary cache: ID is the primary key
	cache *cache.LRUWithExpires[types.ID, *database.ProjectInfo]

	// Secondary index: API key -> ID mapping
	apiKeyToID sync.Map // map[string]types.ID

	// Third index: Secret key -> ID mapping
	secretKeyToID sync.Map // map[string]types.ID
}

// NewProjectCache creates a new project cache with the given size and TTL.
func NewProjectCache(size int, ttl time.Duration) (*ProjectCache, error) {
	pc := &ProjectCache{
		apiKeyToID:    sync.Map{},
		secretKeyToID: sync.Map{},
	}

	// Create cache with eviction callback to clean up indices
	onEvict := func(id types.ID, info *database.ProjectInfo) {
		// When an entry is evicted from primary cache (by TTL or LRU),
		// remove it from the indices as well
		pc.apiKeyToID.Delete(info.PublicKey)
		pc.secretKeyToID.Delete(info.SecretKey)
	}

	c, err := cache.NewLRUWithExpires[types.ID, *database.ProjectInfo](
		size,
		ttl,
		"project",
		onEvict,
	)
	if err != nil {
		return nil, err
	}

	pc.cache = c
	return pc, nil
}

// Name returns the cache name.
func (pc *ProjectCache) Name() string {
	return pc.cache.Name()
}

// Stats returns the cache statistics.
func (pc *ProjectCache) Stats() *cache.Stats {
	return pc.cache.Stats()
}

// Len returns the number of items in the cache.
func (pc *ProjectCache) Len() int {
	return pc.cache.Len()
}

// GetByID retrieves a project by ID.
func (pc *ProjectCache) GetByID(id types.ID) (*database.ProjectInfo, bool) {
	return pc.cache.Get(id)
}

// GetByAPIKey retrieves a project by API key.
func (pc *ProjectCache) GetByAPIKey(apiKey string) (*database.ProjectInfo, bool) {
	// Look up ID from secondary index
	idVal, ok := pc.apiKeyToID.Load(apiKey)
	if !ok {
		return nil, false
	}

	id := idVal.(types.ID)

	// Get from primary cache. The entry must still carry this key: an index
	// entry can outlive a key rotation, and serving it would let a revoked
	// key authenticate.
	info, found := pc.cache.Get(id)
	if !found || info.PublicKey != apiKey {
		// The primary entry was evicted or no longer carries this key.
		// Clean up the stale secondary index entry.
		pc.apiKeyToID.CompareAndDelete(apiKey, id)
		return nil, false
	}

	return info, true
}

// GetBySecretKey retrieves a project by secret key.
func (pc *ProjectCache) GetBySecretKey(secretKey string) (*database.ProjectInfo, bool) {
	// Look up ID from third index
	idVal, ok := pc.secretKeyToID.Load(secretKey)
	if !ok {
		return nil, false
	}

	id := idVal.(types.ID)

	// Get from primary cache. The entry must still carry this key: an index
	// entry can outlive a key rotation, and serving it would let a revoked
	// secret key authenticate.
	info, found := pc.cache.Get(id)
	if !found || info.SecretKey != secretKey {
		// The primary entry was evicted or no longer carries this key.
		// Clean up the stale third index entry.
		pc.secretKeyToID.CompareAndDelete(secretKey, id)
		return nil, false
	}
	return info, true
}

// Add adds a project to the cache. If the cache already holds the project
// with different keys (e.g. after a key rotation), the old keys' index
// entries are dropped, because replacing a value in the LRU does not run the
// eviction callback.
//
// Add is not atomic across the LRU and the two indexes, so concurrent Adds
// and Removes of the same project can still leave an index entry whose
// project now carries other keys. Those entries are harmless: GetByAPIKey and
// GetBySecretKey only serve an entry whose current key equals the looked-up
// key, and drop the stale index entry otherwise.
func (pc *ProjectCache) Add(info *database.ProjectInfo) {
	project := info.DeepCopy()
	prev, hadPrev := pc.cache.Peek(info.ID)

	// Add to primary cache
	pc.cache.Add(info.ID, project)

	// Update secondary index
	pc.apiKeyToID.Store(info.PublicKey, info.ID)

	// Update third index
	pc.secretKeyToID.Store(info.SecretKey, info.ID)

	// Drop the index entries of the replaced keys.
	if hadPrev {
		if prev.PublicKey != info.PublicKey {
			pc.apiKeyToID.CompareAndDelete(prev.PublicKey, info.ID)
		}
		if prev.SecretKey != info.SecretKey {
			pc.secretKeyToID.CompareAndDelete(prev.SecretKey, info.ID)
		}
	}
}

// Remove removes a project from the cache using both API key and ID.
func (pc *ProjectCache) Remove(id types.ID) {
	if info, ok := pc.cache.Peek(id); ok {
		pc.apiKeyToID.Delete(info.PublicKey)
		pc.secretKeyToID.Delete(info.SecretKey)
	}
	pc.cache.Remove(id)
}

// Purge removes all entries from the cache.
func (pc *ProjectCache) Purge() {
	pc.cache.Purge()
	pc.apiKeyToID.Range(func(key, _ any) bool {
		pc.apiKeyToID.Delete(key)
		return true
	})
	pc.secretKeyToID.Range(func(key, _ any) bool {
		pc.secretKeyToID.Delete(key)
		return true
	})
}
