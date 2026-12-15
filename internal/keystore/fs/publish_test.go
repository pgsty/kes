// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package fs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	sdk "github.com/minio/kms-go/kes"
)

func TestConcurrentPublish(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	var created atomic.Int32
	for range 12 {
		wg.Go(func() {
			s, err := NewStore(dir)
			if err != nil {
				t.Error(err)
				return
			}
			if err = s.Create(t.Context(), "one", []byte("complete")); err == nil {
				created.Add(1)
			} else if !errors.Is(err, sdk.ErrKeyExists) {
				t.Error(err)
			}
			b, err := s.Get(t.Context(), "one")
			if err != nil || string(b) != "complete" {
				t.Errorf("incomplete key: %q, %v", b, err)
			}
		})
	}
	wg.Wait()
	if created.Load() != 1 {
		t.Fatalf("creators: %d", created.Load())
	}
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = s.Replace(ctx, "one", []byte("partial")); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled replace: %v", err)
	}
	b, err := s.Get(t.Context(), "one")
	if err != nil || string(b) != "complete" {
		t.Errorf("original: %q, %v", b, err)
	}
	if err = os.WriteFile(filepath.Join(dir, stagingPrefix+"interrupted"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	names, _, err := s.List(t.Context(), "", -1)
	if err != nil || len(names) != 1 || names[0] != "one" {
		t.Fatalf("visible names: %v %v", names, err)
	}
}
