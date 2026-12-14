// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package kes

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/kes/internal/crypto"
	sdk "github.com/minio/kms-go/kes"
)

// Hold one store snapshot past a concurrent delete and create if they are
// allowed to pass the read. The last read must see the new incarnation.
type delayedStore struct {
	unavailableStore
	first             atomic.Bool
	snapshot, release chan struct{}
}

func (s *delayedStore) Get(ctx context.Context, name string) ([]byte, error) {
	value, err := s.unavailableStore.Get(ctx, name)
	if s.first.CompareAndSwap(false, true) {
		close(s.snapshot)
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return value, err
}

func testKeyVersion(t *testing.T) crypto.KeyVersion {
	t.Helper()
	key, err := crypto.GenerateSecretKey(crypto.AES256, nil)
	if err != nil {
		t.Fatal(err)
	}
	mac, err := crypto.GenerateHMACKey(crypto.SHA256, nil)
	if err != nil {
		t.Fatal(err)
	}
	return crypto.KeyVersion{Key: key, HMACKey: mac, CreatedAt: time.Now().UTC()}
}

func TestCacheConcurrentRecreate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := &delayedStore{snapshot: make(chan struct{}), release: make(chan struct{})}
	c := newCache(store, &CacheConfig{})
	defer c.Close()
	old, next := testKeyVersion(t), testKeyVersion(t)
	raw, err := crypto.EncodeKeyVersion(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, "test", raw); err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() { _, err := c.Get(ctx, "test"); read <- err }()
	select {
	case <-store.snapshot:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	changed := make(chan error, 1)
	go func() {
		if err := c.Delete(ctx, "test"); err != nil {
			changed <- err
			return
		}
		changed <- c.Create(ctx, "test", next)
	}()
	select {
	case err := <-changed:
		close(store.release)
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(100 * time.Millisecond):
		close(store.release)
		if err := <-changed; err != nil {
			t.Fatal(err)
		}
	}
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	if got, err := c.Get(ctx, "test"); err != nil || got != next {
		t.Fatalf("stale key after recreate: %v", err)
	}
}

func TestCacheMissingDelete(t *testing.T) {
	ctx := t.Context()
	store := &MemKeyStore{}
	c := newCache(store, &CacheConfig{})
	defer c.Close()
	if err := c.Create(ctx, "test", testKeyVersion(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "test"); !errors.Is(err, sdk.ErrKeyNotFound) {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "test"); !errors.Is(err, sdk.ErrKeyNotFound) {
		t.Fatalf("cached deleted key: %v", err)
	}
}

func TestPeerRecreate(t *testing.T) {
	for _, mode := range []string{"local-create", "peer-create", "local-import", "peer-import"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := &MemKeyStore{}
			a, ua := startServer(ctx, &Config{Keys: store})
			defer a.Close()
			b, ub := startServer(ctx, &Config{Keys: store})
			defer b.Close()
			ca, cb := defaultClient(ua), defaultClient(ub)
			for _, name := range []string{"dek", "enc", "mac", "read"} {
				if err := ca.CreateKey(ctx, name); err != nil {
					t.Fatal(err)
				}
				if _, err := ca.DescribeKey(ctx, name); err != nil {
					t.Fatal(err)
				}
				if err := cb.DeleteKey(ctx, name); err != nil {
					t.Fatal(err)
				}
				writer := ca
				if mode == "peer-create" || mode == "peer-import" {
					writer = cb
				}
				var err error
				if mode == "local-import" || mode == "peer-import" {
					err = writer.ImportKey(ctx, name, &sdk.ImportKeyRequest{Key: make([]byte, 32), Cipher: sdk.AES256})
				} else {
					err = writer.CreateKey(ctx, name)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			cold, uc := startServer(ctx, &Config{Keys: store})
			defer cold.Close()
			cc := defaultClient(uc)
			aad := []byte("context")
			dek, err := ca.GenerateKey(ctx, "dek", aad)
			if err != nil {
				t.Fatal(err)
			}
			if plain, err := cc.Decrypt(ctx, "dek", dek.Ciphertext, aad); err != nil || !bytes.Equal(plain, dek.Plaintext) {
				t.Errorf("cold DEK read: %v", err)
			}
			msg := []byte("new data")
			sealed, err := ca.Encrypt(ctx, "enc", msg, aad)
			if err != nil {
				t.Fatal(err)
			}
			if plain, err := cc.Decrypt(ctx, "enc", sealed, aad); err != nil || !bytes.Equal(plain, msg) {
				t.Errorf("cold ciphertext read: %v", err)
			}
			sum, err := ca.HMAC(ctx, "mac", msg)
			if err != nil {
				t.Fatal(err)
			}
			if other, err := cc.HMAC(ctx, "mac", msg); err != nil || !bytes.Equal(sum, other) {
				t.Errorf("different MAC on cold server: %v", err)
			}
			sealed, err = cc.Encrypt(ctx, "read", msg, aad)
			if err != nil {
				t.Fatal(err)
			}
			if plain, err := ca.Decrypt(ctx, "read", sealed, aad); err != nil || !bytes.Equal(plain, msg) {
				t.Errorf("warm peer read: %v", err)
			}
			if _, err := ca.Decrypt(ctx, "read", sealed, []byte("different")); err == nil {
				t.Fatal("accepted incorrect context")
			}
		})
	}
}

type unavailableStore struct {
	MemKeyStore
	unavailable atomic.Bool
}

func (s *unavailableStore) Get(ctx context.Context, name string) ([]byte, error) {
	if s.unavailable.Load() {
		return nil, errors.New("offline")
	}
	return s.MemKeyStore.Get(ctx, name)
}

func TestOfflineNoNewCiphertext(t *testing.T) {
	ctx := t.Context()
	store := &unavailableStore{}
	srv, addr := startServer(ctx, &Config{Keys: store, Cache: &CacheConfig{ExpiryOffline: time.Minute}})
	defer srv.Close()
	client := defaultClient(addr)
	if err := client.CreateKey(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	dek, err := client.GenerateKey(ctx, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	store.unavailable.Store(true)
	if _, err := client.GenerateKey(ctx, "test", nil); err == nil {
		t.Error("generated DEK with unconfirmed key")
	}
	if _, err := client.Encrypt(ctx, "test", []byte("data"), nil); err == nil {
		t.Error("encrypted with unconfirmed key")
	}
	if _, err := client.HMAC(ctx, "test", []byte("data")); err == nil {
		t.Error("MAC with unconfirmed key")
	}
	if plain, err := client.Decrypt(ctx, "test", dek.Ciphertext, nil); err != nil || !bytes.Equal(plain, dek.Plaintext) {
		t.Errorf("offline decrypt: %v", err)
	}
}

func TestOfflineAfterCreateConflict(t *testing.T) {
	for _, mode := range []string{"unchanged", "peer-replaced", "refresh-unavailable"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := &unavailableStore{}
			a, ua := startServer(ctx, &Config{Keys: store, Cache: &CacheConfig{ExpiryOffline: time.Minute}})
			defer a.Close()
			b, ub := startServer(ctx, &Config{Keys: store})
			defer b.Close()
			ca, cb := defaultClient(ua), defaultClient(ub)
			if err := ca.CreateKey(ctx, "key"); err != nil {
				t.Fatal(err)
			}
			dek, err := ca.GenerateKey(ctx, "key", nil)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "peer-replaced" {
				if err := cb.DeleteKey(ctx, "key"); err != nil {
					t.Fatal(err)
				}
				if err := cb.CreateKey(ctx, "key"); err != nil {
					t.Fatal(err)
				}
				dek, err = cb.GenerateKey(ctx, "key", nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			store.unavailable.Store(mode == "refresh-unavailable")
			if err := ca.CreateKey(ctx, "key"); !errors.Is(err, sdk.ErrKeyExists) {
				t.Fatalf("expected a create conflict: %v", err)
			}
			store.unavailable.Store(true)
			plain, err := ca.Decrypt(ctx, "key", dek.Ciphertext, nil)
			if err != nil || !bytes.Equal(plain, dek.Plaintext) {
				t.Fatalf("offline decrypt after conflict: %v", err)
			}
		})
	}
}

// A request can take an old snapshot and finish after another reader has
// observed a peer's replacement or deletion. Neither a stale success nor a
// stale absence may displace the newer result.
func TestCacheDelayedCurrent(t *testing.T) {
	for _, mode := range []string{"replace", "delete", "create"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store := &delayedStore{snapshot: make(chan struct{}), release: make(chan struct{})}
			c := newCache(store, &CacheConfig{ExpiryOffline: time.Minute})
			defer c.Close()
			if mode != "create" {
				if err := c.Create(ctx, "key", testKeyVersion(t)); err != nil {
					t.Fatal(err)
				}
			}
			type result struct {
				key crypto.KeyVersion
				err error
			}
			delayed := make(chan result, 1)
			go func() {
				key, err := c.Current(ctx, "key")
				delayed <- result{key, err}
			}()
			select {
			case <-store.snapshot:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode != "create" {
				if err := store.Delete(ctx, "key"); err != nil {
					t.Fatal(err)
				}
			}
			next := testKeyVersion(t)
			if mode != "delete" {
				raw, err := crypto.EncodeKeyVersion(next)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Create(ctx, "key", raw); err != nil {
					t.Fatal(err)
				}
			}
			current, err := c.Current(ctx, "key")
			close(store.release)
			late := <-delayed
			if mode == "delete" {
				if !errors.Is(err, sdk.ErrKeyNotFound) || !errors.Is(late.err, sdk.ErrKeyNotFound) {
					t.Fatalf("read after deletion: current %v, delayed %v", err, late.err)
				}
				if _, ok := c.cache.Get("key"); ok {
					t.Fatal("late read restored the deleted key")
				}
				return
			}
			if err != nil || current != next {
				t.Fatalf("fresh read: %v", err)
			}
			if mode == "replace" && (late.err != nil || late.key != next) {
				t.Fatalf("late read returned stale key: %v", late.err)
			}
			store.unavailable.Store(true)
			if cached, err := c.Get(ctx, "key"); err != nil || cached != next {
				t.Fatalf("offline cache lost replacement: %v", err)
			}
		})
	}
}
