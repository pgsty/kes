// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBarrierZeroValue(t *testing.T) {
	t.Run("Lock", func(*testing.T) {
		var b Barrier[int]
		b.Lock(0)
		b.Unlock(0)
	})
	t.Run("Unlock", func(t *testing.T) {
		defer func() {
			const Msg = "cache: unlock of unlocked Barrier key"

			switch err := recover(); {
			case err == nil:
				t.Fatal("Unlock should have panic'ed")
			case err != Msg:
				t.Fatalf("Panic should be '%v' - got '%v'", Msg, err)
			}
		}()

		var b Barrier[int]
		b.Lock(0)
		b.Unlock(1) // Panic
	})
}

func TestBarrierLock(t *testing.T) {
	const N = 3
	var (
		b   Barrier[int]
		ctr [N]atomic.Uint32
		wg  sync.WaitGroup
	)
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			runtime.Gosched() // make a potential race condition more likely

			defer wg.Done()

			b.Lock(i % N)
			defer b.Unlock(i % N)

			defer ctr[i%N].Add(^uint32(0)) // ctr = ctr - 1 | Ref: sync/atomic docs

			if ctr[i%N].Load() != 0 {
				t.Errorf("Concurrent access to counter detected: Barrier allows concurrent access to %d", i)
			}
			ctr[i%N].Add(1)
			time.Sleep(10 * time.Microsecond) // make a potential race condition more likely
		}(i)
	}
	wg.Wait()
}

func TestBarrierReadPublication(t *testing.T) {
	var b Barrier[string]
	first := b.RLock("key")
	second := b.RLock("key")
	other := b.RLock("other")
	value := 0
	if !second.Publish(func() { value = 2 }) || first.Publish(func() { value = 1 }) || value != 2 {
		t.Fatal("a late reader overwrote a newer result")
	}
	if !other.Publish(func() {}) {
		t.Fatal("independent key suppressed")
	}
	b.RUnlock("key")
	b.RUnlock("other")
	b.RUnlock("key")
	if len(b.keys) != 0 {
		t.Fatal("retained a completed read")
	}
}

func TestCanceledBarrierWait(t *testing.T) {
	var b Barrier[string]
	b.Lock("held")
	defer b.Unlock("held")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 2)
	go func() { done <- b.LockContext(ctx, "held") }()
	go func() { _, err := b.RLockContext(ctx, "held"); done <- err }()
	cancel()
	for range 2 {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waiting for a key lock ignored cancellation")
		}
	}
}
