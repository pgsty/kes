// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package kes

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minio/kes/internal/crypto"
)

type transientStore struct {
	MemKeyStore
	down   atomic.Bool
	probes atomic.Int32
}

func (s *transientStore) Status(context.Context) (KeyStoreState, error) {
	s.probes.Add(1)
	if s.down.Load() {
		return KeyStoreState{}, errors.New("store offline")
	}
	return KeyStoreState{}, nil
}

func TestCacheOfflineWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &transientStore{}
		c := newCache(store, &CacheConfig{Expiry: time.Minute, ExpiryOffline: 21 * time.Second})
		defer c.Close()
		advance := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		c.cache.Set("key", &cacheEntry{})
		synctest.Wait()
		advance(10 * time.Second)
		store.down.Store(true)
		advance(10 * time.Second)
		if !c.offline.Load() {
			t.Fatal("failed probe did not start offline mode")
		}
		advance(time.Second)
		if _, ok := c.cache.Get("key"); !ok {
			t.Fatal("cache expired with the server clock")
		}
		store.down.Store(false)
		advance(9 * time.Second)
		if c.offline.Load() {
			t.Fatal("recovery did not stop offline mode")
		}
		store.down.Store(true)
		advance(30 * time.Second)
		if _, ok := c.cache.Get("key"); !ok {
			t.Fatal("recovery did not cancel the previous expiry")
		}
		advance(time.Second)
		if _, ok := c.cache.Get("key"); ok {
			t.Fatal("offline cache retained beyond deadline")
		}
	})
}

func TestNoCache(t *testing.T) {
	store := &MemKeyStore{}
	c := newCache(store, nil)
	defer c.Close()
	data, err := crypto.GenerateSecretKey(crypto.AES256, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hmac, err := crypto.GenerateHMACKey(crypto.SHA256, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Create(t.Context(), "key", crypto.KeyVersion{Key: data, HMACKey: hmac}); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Get(t.Context(), "key"); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.cache.Get("key"); ok {
		t.Fatal("nil cache config retained key")
	}
}

func TestReloadRejectsIncompletePredefinedKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &transientStore{}
		if err := store.Create(t.Context(), "incomplete", []byte("CgA=")); err != nil {
			t.Fatal(err)
		}
		srv := &Server{started: true}
		old := &serverState{}
		srv.state.Store(old)
		cfg := &Config{Keys: store, Cache: &CacheConfig{ExpiryOffline: time.Minute}, TLS: &tls.Config{ClientAuth: tls.RequestClientCert, Certificates: []tls.Certificate{defaultServerCertificate()}}, PredefinedKeys: []Key{{Name: "incomplete"}}}
		if _, err := srv.Update(cfg); err == nil || srv.state.Load() != old {
			t.Fatal("replaced a working configuration with an invalid store")
		}
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if store.probes.Load() != 0 {
			t.Fatal("failed reload leaked a background probe")
		}
	})
}
