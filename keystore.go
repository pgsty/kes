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
	keys cache.Map[string, []byte]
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
	c := &keyCache{store: store, stop: stop, disabled: conf == nil}
	if conf == nil {
		return c
	}
	expiry, unused, offline := conf.Expiry, conf.ExpiryUnused, conf.ExpiryOffline
	if expiry > 0 {
		go c.gc(ctx, expiry, func() {
			if !c.offline.Load() {
				c.cache.DeleteAll()
			}
		})
	}
	if unused > 0 && (expiry <= 0 || unused <= expiry) {
		go c.gc(ctx, unused/2, func() {
			if !c.offline.Load() {
				c.cache.DeleteFunc(func(_ string, e *cacheEntry) bool { return !e.Used.Swap(false) })
			}
		})
	}
	if offline > 0 {
		go c.monitor(ctx, offline)
	}
	return c
}

// Start the offline window at the first failed probe, not at server startup.
// A successful probe ends that window, so a later failure has its own timer.
func (c *keyCache) monitor(ctx context.Context, expiry time.Duration) {
	const interval = 10 * time.Second
	var timer *time.Timer
	c.gc(ctx, interval, func() {
		probe, cancel := context.WithTimeout(ctx, interval)
		_, err := c.store.Status(probe)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			if c.offline.Swap(false) {
				timer.Stop()
			}
		} else if !c.offline.Swap(true) {
			timer = time.AfterFunc(expiry, c.cache.DeleteAll)
		}
	})
	if timer != nil {
		timer.Stop()
	}
}

// keyCache is an in-memory cache for keys fetched from a Keystore.
// A keyCache runs a background garbage collector that periodically
// evicts cache entries based on a CacheConfig.
type keyCache struct {
	disabled bool
	store    KeyStore
	cache    cache.Map[string, *cacheEntry]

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

// Status always probes the store. A cached failure must not hide recovery.
func (c *keyCache) Status(ctx context.Context) (KeyStoreState, error) {
	return c.store.Status(ctx)
}

// Create creates a new key with the given name if and only if
// no such entry exists. Otherwise, kes.ErrKeyExists is returned.
func (c *keyCache) Create(ctx context.Context, name string, key crypto.KeyVersion) error {
	b, err := crypto.EncodeKeyVersion(key)
	if err != nil {
		return err
	}

	if err := c.barrier.LockContext(ctx, name); err != nil {
		return err
	}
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
	if err := c.barrier.LockContext(ctx, name); err != nil {
		return err
	}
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
		read, lockErr := c.barrier.RLockContext(ctx, name)
		if lockErr != nil {
			return crypto.KeyVersion{}, lockErr
		}
		defer c.barrier.RUnlock(name)
		return c.load(ctx, name, &read)
	}()
	if err != errSuperseded {
		return key, err
	}

	// Concurrent reads disagreed. Resolve the ordering with one fresh
	// read, serialized against both other reads and local changes.
	if err := c.barrier.LockContext(ctx, name); err != nil {
		return crypto.KeyVersion{}, err
	}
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
	if err := c.barrier.LockContext(ctx, name); err != nil {
		return crypto.KeyVersion{}, err
	}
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

	if c.disabled {
		return k, err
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
