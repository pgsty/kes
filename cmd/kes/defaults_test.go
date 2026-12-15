// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package main

import (
	"testing"
	"time"

	"github.com/minio/kes"
)

func TestCacheDefaults(t *testing.T) {
	for _, d := range []time.Duration{0, 12 * time.Minute} {
		cfg := configureCache(&kes.CacheConfig{Expiry: d})
		want := d
		if d == 0 {
			want = 5 * time.Minute
		}
		if cfg.Expiry != want || cfg.ExpiryUnused != 30*time.Second {
			t.Errorf("any=%s unused omitted: got any=%s unused=%s, want any=%s unused=30s", d, cfg.Expiry, cfg.ExpiryUnused, want)
		}
	}
}
