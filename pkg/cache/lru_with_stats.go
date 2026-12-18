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

// Package cache provides cache implementations with statistics tracking.
package cache

import (
	"hash/maphash"
	"sync"

	lru "github.com/hashicorp/golang-lru/v2"
)

const numShards = 16

var hashSeed = maphash.MakeSeed()

// LRU is a sharded LRU cache wrapper that tracks hit/miss statistics.
// Keys are distributed across multiple shards to reduce lock contention.
type LRU[K comparable, V any] struct {
	shards [numShards]*lru.Cache[K, V]
	// writes serializes the writes to a shard, so that AddIf can check the
	// value there and replace it in one step.
	writes [numShards]sync.Mutex
	stats  *Stats
	name   string
}

// NewLRU creates a new sharded LRU cache with statistics tracking.
func NewLRU[K comparable, V any](size int, name string) (*LRU[K, V], error) {
	perShard := max(size/numShards, 1)

	c := &LRU[K, V]{
		stats: &Stats{},
		name:  name,
	}

	for i := range numShards {
		shard, err := lru.New[K, V](perShard)
		if err != nil {
			return nil, err
		}
		c.shards[i] = shard
	}

	return c, nil
}

// shard returns the shard index for the given key.
func (c *LRU[K, V]) shard(key K) int {
	return int(maphash.Comparable(hashSeed, key) & (numShards - 1))
}

// Get retrieves a value from the cache and updates statistics.
func (c *LRU[K, V]) Get(key K) (V, bool) {
	value, ok := c.shards[c.shard(key)].Get(key)
	if ok {
		c.stats.hits.Add(1)
	} else {
		c.stats.misses.Add(1)
	}
	return value, ok
}

// Add adds a value to the cache.
func (c *LRU[K, V]) Add(key K, value V) bool {
	i := c.shard(key)
	c.writes[i].Lock()
	defer c.writes[i].Unlock()
	return c.shards[i].Add(key, value)
}

// AddIf adds the value if keep, given the value there and whether there is one,
// returns true. No other write to the key comes between the check and the add.
func (c *LRU[K, V]) AddIf(key K, value V, keep func(current V, ok bool) bool) bool {
	i := c.shard(key)
	c.writes[i].Lock()
	defer c.writes[i].Unlock()
	current, ok := c.shards[i].Peek(key)
	if !keep(current, ok) {
		return false
	}
	c.shards[i].Add(key, value)
	return true
}

// PeekOrAdd adds the value unless the key is already there, and returns the
// value already there if it is. The check and the add take one lock, so two
// callers that load the same key at once keep one value between them.
func (c *LRU[K, V]) PeekOrAdd(key K, value V) (V, bool) {
	i := c.shard(key)
	c.writes[i].Lock()
	defer c.writes[i].Unlock()
	previous, ok, _ := c.shards[i].PeekOrAdd(key, value)
	return previous, ok
}

// Contains checks if a key exists in the cache without updating statistics.
func (c *LRU[K, V]) Contains(key K) bool {
	return c.shards[c.shard(key)].Contains(key)
}

// Peek retrieves a value from the cache without updating LRU or statistics.
func (c *LRU[K, V]) Peek(key K) (V, bool) {
	return c.shards[c.shard(key)].Peek(key)
}

// Remove removes a key from the cache.
func (c *LRU[K, V]) Remove(key K) bool {
	i := c.shard(key)
	c.writes[i].Lock()
	defer c.writes[i].Unlock()
	return c.shards[i].Remove(key)
}

// Purge clears all entries from the cache.
func (c *LRU[K, V]) Purge() {
	for i := range numShards {
		c.writes[i].Lock()
		c.shards[i].Purge()
		c.writes[i].Unlock()
	}
}

// Len returns the number of items in the cache.
func (c *LRU[K, V]) Len() int {
	n := 0
	for i := range numShards {
		n += c.shards[i].Len()
	}
	return n
}

// Stats returns the cache statistics.
func (c *LRU[K, V]) Stats() *Stats {
	return c.stats
}

// Name returns the cache name.
func (c *LRU[K, V]) Name() string {
	return c.name
}
