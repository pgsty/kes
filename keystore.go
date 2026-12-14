// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package kes

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"time"

	"github.com/minio/kes/internal/cache"
	"github.com/minio/kes/internal/crypto"
	"github.com/minio/kes/internal/keystore"
	"github.com/minio/kms-go/kes"
)

// Key define a cryptographic key
type Key struct {
	Name string // Name of cryptographic key
}

// A KeyStore stores key-value pairs. It provides durable storage for a
// KES server to persist and access keys. A KeyStore may be modified
// concurrently by different go routines.
type KeyStore interface {
	// Closes the key store and releases associated resources,
	// like background go routines, if any.
	io.Closer

	// Status returns the current state of the KeyStore.
	Status(context.Context) (KeyStoreState, error)

	// Create creates a new entry with the given name if and only
	// if no such entry exists.
	// Otherwise, Create returns kes.ErrKeyExists.
	Create(ctx context.Context, name string, value []byte) error

	// Delete removes the entry. It may return either no error or
	// kes.ErrKeyNotFound if no such entry exists.
	Delete(ctx context.Context, name string) error

	// Get returns the value for the given name. It returns
	// kes.ErrKeyNotFound if no such entry exits.
	Get(ctx context.Context, name string) ([]byte, error)

	// List returns names matching prefix in lexicographic order. If n < 0,
	// return all matches and no continuation. If n == 0, use a default
	// page size. For a partial result, pass the returned opaque cursor as
	// the next prefix. An empty initial prefix matches every name.
	List(ctx context.Context, prefix string, n int) ([]string, string, error)
}

// KeyStoreState is a structure containing information about
// the current state of a KeyStore.
type KeyStoreState struct {
	Latency time.Duration
}

// MemKeyStore is a volatile KeyStore that stores key-value pairs in
// memory. Its zero value is ready and safe to be used concurrently
// from different go routines. It is optimized for reads but not
// well-suited for many writes/deletes.
type MemKeyStore struct {
	keys cache.Cow[string, []byte]
}

var _ KeyStore = (*MemKeyStore)(nil) // compiler check

func (ks *MemKeyStore) String() string { return "In Memory" }

// Status returns the current state of the MemKeyStore.
// It never returns an error.
func (ks *MemKeyStore) Status(context.Context) (KeyStoreState, error) {
	return KeyStoreState{
		Latency: 1 * time.Millisecond,
	}, nil
}

// Create creates a new entry with the given name if and only
// if no such entry exists.
// Otherwise, Create returns kes.ErrKeyExists.
func (ks *MemKeyStore) Create(_ context.Context, name string, value []byte) error {
	if !ks.keys.Add(name, slices.Clone(value)) {
		return kes.ErrKeyExists
	}
	return nil
}

// Delete removes the entry. It may return either no error or
// kes.ErrKeyNotFound if no such entry exists.
func (ks *MemKeyStore) Delete(_ context.Context, name string) error {
	if !ks.keys.Delete(name) {
		return kes.ErrKeyNotFound
	}
	return nil
}

// Get returns the value for the given name. It returns
// kes.ErrKeyNotFound if no such entry exits.
func (ks *MemKeyStore) Get(_ context.Context, name string) ([]byte, error) {
	if val, ok := ks.keys.Get(name); ok {
		return slices.Clone(val), nil
	}
	return nil, kes.ErrKeyNotFound
}

// List implements KeyStore.List.
func (ks *MemKeyStore) List(_ context.Context, prefix string, n int) ([]string, string, error) {
	return keystore.List(ks.keys.Keys(), prefix, n)
}

// Close does nothing and returns no error.
//
// It is implemented to satisfy the KeyStore
// interface.
func (ks *MemKeyStore) Close() error { return nil }

// newCache returns a new keyCache wrapping the KeyStore.
// It caches keys in memory and evicts cache entries based
// on the CacheConfig.
//
// Close the keyCache to release to the stop background
// garbage collector evicting cache entries and release
// associated resources.
func newCache(store KeyStore, conf *CacheConfig) *keyCache {
	ctx, stop := context.WithCancel(context.Background())
	c := &keyCache{
		store: store,
		stop:  stop,
	}

	expiryOffline := conf.ExpiryOffline
	go c.gc(ctx, conf.Expiry, func() {
		if offline := c.offline.Load(); !offline || expiryOffline <= 0 {
			c.cache.DeleteAll()
		}
	})
	go c.gc(ctx, conf.ExpiryUnused/2, func() {
		if offline := c.offline.Load(); !offline || conf.ExpiryOffline <= 0 {
			c.cache.DeleteFunc(func(_ string, e *cacheEntry) bool {
				// We remove an entry if it isn't marked as used.
				// We also change all other entries to unused such
				// that they get evicted on the next GC run unless
				// they're used in between.
				//
				// Therefore, we try to switch the Used flag from
				// true (used) to flase (unused). If this succeeds,
				// the entry was in fact marked as used and must
				// not be removed. Otherwise, the entry wasn't marked
				// as used and we should evict it.
				return !e.Used.CompareAndSwap(true, false)
			})
		}
	})
	go c.gc(ctx, conf.ExpiryOffline, func() {
		if offline := c.offline.Load(); offline && expiryOffline > 0 {
			c.cache.DeleteAll()
		}
	})
	go c.gc(ctx, 10*time.Second, func() {
		_, err := c.store.Status(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			c.offline.Store(true)
		} else {
			c.offline.Store(false)
		}
	})
	return c
}

// keyCache is an in-memory cache for keys fetched from a Keystore.
// A keyCache runs a background garbage collector that periodically
// evicts cache entries based on a CacheConfig.
//
// It uses lock-free concurrency primitives to optimize for fast
// concurrent reads.
type keyCache struct {
	store KeyStore
	cache cache.Cow[string, *cacheEntry]

	// Serialize mutations and cold cache fills by name. Authoritative
	// reads can run concurrently but cannot race a local mutation.
	barrier cache.Barrier[string]

	// Controls whether we treat the cache as offline
	// cache (with different GC config).
	offline atomic.Bool
	stop    func() // Stops the GC
}

// A cache entry with a recently used flag.
type cacheEntry struct {
	Key  crypto.KeyVersion
	Used atomic.Bool
}

// Status returns the current state of the underlying KeyStore.
//
// It immediately returns an error if the backend keystore is not
// reachable and offline caching is enabled.
func (c *keyCache) Status(ctx context.Context) (KeyStoreState, error) {
	if c.offline.Load() {
		return KeyStoreState{}, &keystore.ErrUnreachable{Err: errors.New("keystore is offline")}
	}
	return c.store.Status(ctx)
}

// Create creates a new key with the given name if and only if
// no such entry exists. Otherwise, kes.ErrKeyExists is returned.
func (c *keyCache) Create(ctx context.Context, name string, key crypto.KeyVersion) error {
	b, err := crypto.EncodeKeyVersion(key)
	if err != nil {
		return err
	}

	c.barrier.Lock(name)
	defer c.barrier.Unlock(name)

	err = c.store.Create(ctx, name, b)
	if errors.Is(err, kes.ErrKeyExists) {
		// A duplicate did not change the store. Revalidate a warm key in
		// case a peer replaced it. A transient read failure may still leave
		// the last confirmed key available for decryption.
		if _, ok := c.cache.Get(name); ok {
			_, _ = c.load(ctx, name, nil)
		}
		return kes.ErrKeyExists
	}
	// The creation succeeded or its outcome is ambiguous.
	c.cache.Delete(name)
	return err
}

// Delete deletes the key from the key store and removes it from the
// cache. It may return either no error or kes.ErrKeyNotFound if no
// such entry exists.
func (c *keyCache) Delete(ctx context.Context, name string) error {
	c.barrier.Lock(name)
	defer c.barrier.Unlock(name)

	err := c.store.Delete(ctx, name)
	// A peer may already have removed the key.
	c.cache.Delete(name)
	return err
}

// Current reads the authoritative value before producing new ciphertext or
// a MAC. A local hit cannot prove another process hasn't replaced the key.
// Never fall back to a cached key for these operations, even when offline.
func (c *keyCache) Current(ctx context.Context, name string) (crypto.KeyVersion, error) {
	key, err := func() (crypto.KeyVersion, error) {
		read := c.barrier.RLock(name)
		defer c.barrier.RUnlock(name)
		return c.load(ctx, name, &read)
	}()
	if err != errSuperseded {
		return key, err
	}

	// Concurrent reads disagreed. Resolve the ordering with one fresh
	// read, serialized against both other reads and local changes.
	c.barrier.Lock(name)
	defer c.barrier.Unlock(name)
	return c.load(ctx, name, nil)
}

// Get may use a cached key for decryption. A stale hit must be retried
// with Current if the ciphertext fails authentication.
func (c *keyCache) Get(ctx context.Context, name string) (crypto.KeyVersion, error) {
	if entry, ok := c.cache.Get(name); ok {
		entry.Used.Store(true)
		return entry.Key, nil
	}

	// Coalesce concurrent decryption misses for this name.
	c.barrier.Lock(name)
	defer c.barrier.Unlock(name)

	// Check the cache again, a previous request might have fetched the key
	// while we were blocked by the barrier.
	if entry, ok := c.cache.Get(name); ok {
		entry.Used.Store(true)
		return entry.Key, nil
	}

	return c.load(ctx, name, nil)
}

var errSuperseded = errors.New("kes: concurrent reads returned different key versions")

// load runs under the per-name barrier. An exclusive caller passes nil.
// Only definitive results (including absence) may replace a cached key.
func (c *keyCache) load(ctx context.Context, name string, read *cache.Read) (crypto.KeyVersion, error) {
	if err := ctx.Err(); err != nil {
		return crypto.KeyVersion{}, err
	}
	var k crypto.KeyVersion
	b, err := c.store.Get(ctx, name)
	switch {
	case errors.Is(err, kes.ErrKeyNotFound):
		err = kes.ErrKeyNotFound
	case err != nil:
		return crypto.KeyVersion{}, err
	default:
		k, err = crypto.ParseKeyVersion(b)
	}

	publish := func() {
		if err != nil {
			c.cache.Delete(name)
			return
		}
		// Avoid copying the entire cache on every authoritative read.
		if entry, ok := c.cache.Get(name); ok && entry.Key == k {
			entry.Used.Store(true)
			return
		}
		entry := &cacheEntry{Key: k}
		entry.Used.Store(true)
		c.cache.Set(name, entry)
	}
	if read == nil {
		publish()
	} else if !read.Publish(publish) && err == nil {
		// A later read finished first. Never use an older, different
		// value for new writes, even if it was valid when requested.
		if current, ok := c.cache.Get(name); !ok || current.Key != k {
			return crypto.KeyVersion{}, errSuperseded
		}
	}
	return k, err
}

// List keeps the wire cursor independent of store-specific page tokens.
// Store implementations need only honor the documented all-matches mode.
func (c *keyCache) List(ctx context.Context, prefix, cursor string) ([]string, string, error) {
	names, next, err := c.store.List(ctx, prefix, -1)
	if err != nil {
		return nil, "", err
	}
	if next != "" {
		return nil, "", errors.New("keystore returned an incomplete key listing")
	}
	return keystore.List(names, cursor, keystore.PageSize)
}

// Close stops the cache's background garbage collector and
// releases associated resources.
func (c *keyCache) Close() error {
	c.stop()
	return c.store.Close()
}

// gc executes f periodically until the ctx.Done() channel returns.
func (c *keyCache) gc(ctx context.Context, interval time.Duration, f func()) {
	if interval <= 0 {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			f()
		case <-ctx.Done():
			return
		}
	}
}
