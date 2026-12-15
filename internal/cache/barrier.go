// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/semaphore"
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

// A writer acquires every permit. Readers acquire one each. The weighted
// semaphore lets both kinds of waiters leave as soon as their request ends.
const writerWeight = 1 << 30

// Lock acquires exclusive access to key.
func (b *Barrier[K]) Lock(key K) { _ = b.LockContext(context.Background(), key) }

// LockContext acquires exclusive access or returns the context error.
func (b *Barrier[K]) LockContext(ctx context.Context, key K) error {
	if err := b.add(key).gate.Acquire(ctx, writerWeight); err != nil {
		b.remove(key)
		return err
	}
	return nil
}

// RLock acquires a read lock and orders publications for this key.
func (b *Barrier[K]) RLock(key K) Read {
	read, _ := b.RLockContext(context.Background(), key)
	return read
}

// RLockContext acquires a read lock or returns the context error.
func (b *Barrier[K]) RLockContext(ctx context.Context, key K) (Read, error) {
	m := b.add(key)
	if err := m.gate.Acquire(ctx, 1); err != nil {
		b.remove(key)
		return Read{}, err
	}
	return Read{m: m, seq: m.started.Add(1)}, nil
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
func (b *Barrier[K]) RUnlock(key K) { b.remove(key).gate.Release(1) }

// Unlock unlocks the key.
// It is a run-time error if the key is not locked on entry
// to Unlock.
//
// A Barrier is not associated with a particular goroutine.
// It is allowed for one goroutine to lock one Barrier key
// and then arrange for another goroutine to unlock this key.
func (b *Barrier[K]) Unlock(key K) { b.remove(key).gate.Release(writerWeight) }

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
		m = &barrier{gate: semaphore.NewWeighted(writerWeight)}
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
	gate *semaphore.Weighted

	started   atomic.Uint64
	mu        sync.Mutex
	published uint64

	// N is the number of goroutines that have
	// acquired / are trying to acquire the lock.
	N uint
}
