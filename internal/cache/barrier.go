// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package cache

import (
	"sync"
	"sync/atomic"
)

// A Barrier is a mutual exclusion lock per key K.
//
// The zero value for a Barrier is an unlocked mutex.
//
// A Barrier must not be copied after first use.
type Barrier[K comparable] struct {
	mu   sync.Mutex
	keys map[K]*barrier
}

// Lock locks the key.
//
// If the key is already in use, the calling goroutine
// blocks until the key is available.
func (b *Barrier[K]) Lock(key K) { b.add(key).Lock() }

// RLock acquires shared access to key. Readers of the same key can run
// concurrently while creation and deletion require an exclusive lock.
func (b *Barrier[K]) RLock(key K) Read {
	m := b.add(key)
	m.RLock()
	return Read{m: m, seq: m.started.Add(1)}
}

// A Read orders publications by the start of each overlapping read.
// It is valid only while its caller holds the shared lock.
type Read struct {
	m   *barrier
	seq uint64
}

// Publish runs f unless a later reader already published its result.
// Backend calls can run concurrently. Only publication is serialized.
func (r Read) Publish(f func()) bool {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if r.seq <= r.m.published {
		return false
	}
	f()
	r.m.published = r.seq
	return true
}

// RUnlock releases a shared lock on key.
func (b *Barrier[K]) RUnlock(key K) { b.remove(key).RUnlock() }

// Unlock unlocks the key.
// It is a run-time error if the key is not locked on entry
// to Unlock.
//
// A Barrier is not associated with a particular goroutine.
// It is allowed for one goroutine to lock one Barrier key
// and then arrange for another goroutine to unlock this key.
func (b *Barrier[K]) Unlock(key K) { b.remove(key).Unlock() }

// add adds a new barrier for the given key, if non exist,
// or returns the existing barrier.
func (b *Barrier[K]) add(key K) *barrier {
	b.mu.Lock()
	defer b.mu.Unlock()

	m, ok := b.keys[key]
	if !ok {
		if b.keys == nil {
			b.keys = make(map[K]*barrier)
		}
		m = new(barrier)
		b.keys[key] = m
	}

	m.N++
	return m
}

func (b *Barrier[K]) remove(key K) *barrier {
	b.mu.Lock()
	defer b.mu.Unlock()

	m, ok := b.keys[key]
	if !ok {
		// This is the equivalent of calling Unlock
		// on a unlocked sync.Mutex.
		panic("cache: unlock of unlocked Barrier key")
	}
	m.N--

	if m.N == 0 {
		// Once N reaches 0, the barrier can be removed
		// since no goroutine is trying to acquire a lock
		// for this key.
		delete(b.keys, key)
	}
	return m
}

type barrier struct {
	sync.RWMutex

	started   atomic.Uint64
	mu        sync.Mutex
	published uint64

	// N is the number of goroutines that have
	// acquired / are trying to acquire the lock.
	N uint
}
