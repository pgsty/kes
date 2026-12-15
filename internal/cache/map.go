// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package cache

import (
	"maps"
	"sync"
)

// Map is a concurrent key cache. Updates change a single entry in place
// so warming N keys does not copy N progressively larger maps.
// The zero value is ready to use and has no capacity limit.
type Map[K comparable, V any] struct {
	mu       sync.RWMutex
	entries  map[K]V
	capacity int
}

// NewMap returns a cache with no limit if capacity is non-positive.
func NewMap[K comparable, V any](capacity int) *Map[K, V] {
	return &Map[K, V]{capacity: capacity}
}

// Get looks up a key without copying the stored value.
func (c *Map[K, V]) Get(key K) (V, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.entries[key]
	return v, ok
}

// Set inserts or replaces an entry unless the cache has no free slot.
func (c *Map[K, V]) Set(key K, value V) bool { return c.put(key, value, true) }

// Add inserts an entry only if the key is absent.
func (c *Map[K, V]) Add(key K, value V) bool { return c.put(key, value, false) }

func (c *Map[K, V]) put(key K, value V, replace bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; ok {
		if !replace {
			return false
		}
	} else if c.capacity > 0 && len(c.entries) >= c.capacity {
		return false
	}
	if c.entries == nil {
		c.entries = make(map[K]V)
	}
	c.entries[key] = value
	return true
}

// Delete removes key and reports whether it was present.
func (c *Map[K, V]) Delete(key K) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.entries[key]
	delete(c.entries, key)
	return ok
}

// DeleteAll drops all entries.
func (c *Map[K, V]) DeleteAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}

// DeleteFunc calls f with the write lock held. f must not call back into c.
func (c *Map[K, V]) DeleteFunc(f func(K, V) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.entries, f)
}

// Keys returns a snapshot of the key names in unspecified order.
func (c *Map[K, V]) Keys() []K {
	c.mu.RLock()
	defer c.mu.RUnlock()
	keys := make([]K, 0, len(c.entries))
	for k := range c.entries {
		keys = append(keys, k)
	}
	return keys
}
