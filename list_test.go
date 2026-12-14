// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package kes

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/minio/kes/internal/keystore"
	sdk "github.com/minio/kms-go/kes"
)

type listStore struct {
	MemKeyStore
	names []string
}

func (s *listStore) List(_ context.Context, prefix string, n int) ([]string, string, error) {
	return keystore.List(slices.Clone(s.names), prefix, n)
}

func TestListKeysPages(t *testing.T) {
	ctx := t.Context()
	store := &listStore{}
	var names []string
	// Enough 80-character names to exceed the SDK's 1 MiB response limit if
	// the service ever sends the entire set in a single response.
	for i := 0; i < 13000; i++ {
		names = append(names, fmt.Sprintf("team-%05d%s", i, strings.Repeat("a", 69)))
	}
	names = append(names, "team-aaa", "team-aaa1", "team-zzz", "team0", "z")
	// Build the fixture once. Avoid quadratic copy-on-write setup.
	for _, name := range names {
		if !validName(name) {
			t.Fatal(name)
		}
	}
	store.names = names
	srv, addr := startServer(ctx, &Config{Keys: store})
	defer srv.Close()
	c := defaultClient(addr)
	for _, pat := range []string{"", "*", "team-*", "team", "team-aaa*", "missing"} {
		var want, got []string
		for _, name := range names {
			if strings.HasPrefix(name, strings.TrimSuffix(pat, "*")) {
				want = append(want, name)
			}
		}
		cur := pat
		for page := 0; ; page++ {
			group, next, err := c.ListKeys(ctx, cur, -1)
			if err != nil {
				t.Fatalf("list %q page %d: %v", pat, page, err)
			}
			if len(group) > 1024 || (next != "" && (len(group) == 0 || next == cur)) || len(got)+len(group) > len(want) {
				t.Fatalf("invalid page %d for %q (%d names)", page, pat, len(group))
			}
			got = append(got, group...)
			if next == "" {
				break
			}
			cur = next
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: returned %d, want %d in order", pat, len(got), len(want))
		}
	}
	iter := &sdk.ListIter[string]{NextFunc: c.ListKeys}
	for i, want := range names {
		if got, err := iter.Next(ctx); err != nil || got != want {
			t.Fatalf("item %d: %q, %v", i, got, err)
		}
	}
}

func TestListKeysInvalidCursor(t *testing.T) {
	ctx := t.Context()
	srv, addr := startServer(ctx, &Config{Keys: &MemKeyStore{}})
	defer srv.Close()
	client := defaultClient(addr)
	for _, pattern := range []string{"team~", "team-*~YQ", "team~YQ~", "x*y", "team~Lw", "team~" + strings.Repeat("YWFh", 26)} {
		if _, _, err := client.ListKeys(ctx, pattern, -1); err == nil {
			t.Errorf("accepted invalid pattern or continuation %q", pattern)
		}
	}
}
