// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package keystore

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestList(t *testing.T) {
	for i, test := range listTests {
		list, continueAt, err := List(test.Names, test.Prefix, test.N)
		if err != nil {
			t.Fatalf("Test %d: failed to list: %v", i, err)
		}

		if !slices.Equal(list, test.List) {
			t.Fatalf("Test %d: listing does not match: got '%v' - want '%v'", i, list, test.List)
		}
		if continueAt != "" {
			var prefix string
			prefix, continueAt, err = ListStart(continueAt)
			if err != nil || prefix != test.Prefix {
				t.Fatalf("invalid continuation for prefix %q: %v", test.Prefix, err)
			}
		}
		if continueAt != test.ContinueAt {
			t.Fatalf("Test %d: continue at does not match: got '%s' - want '%s'", i, continueAt, test.ContinueAt)
		}
	}
}

var listTests = []struct {
	Names  []string
	Prefix string
	N      int

	List       []string
	ContinueAt string
}{
	{
		Names: []string{},
		List:  []string{},
	},
	{
		Names: []string{"my-key", "my-key2", "0-key", "1-key"},
		List:  []string{"0-key", "1-key", "my-key", "my-key2"},
	},
	{
		Names:  []string{"my-key", "my-key2", "0-key", "1-key"},
		Prefix: "my",
		List:   []string{"my-key", "my-key2"},
	},
	{
		Names:      []string{"my-key", "my-key2", "0-key", "1-key"},
		Prefix:     "my",
		N:          1,
		List:       []string{"my-key"},
		ContinueAt: "my-key2",
	},
}

func TestListPagination(t *testing.T) {
	for _, n := range []int{1023, 1024, 1025, 1026, 2049} {
		input := []string{"aaa", "item", "item0", "item00", "item000", "item0000a", "item0000b", "itezz", "other"}
		for i := range n {
			input = append(input, fmt.Sprintf("item%04d", i))
		}
		slices.Sort(input)
		for _, prefix := range []string{"", "item", "item0", "item0000", "itezz", "no-match"} {
			var want []string
			for _, name := range input {
				if strings.HasPrefix(name, prefix) {
					want = append(want, name)
				}
			}
			for _, limit := range []int{-1, 0, 1, 3, 1024, 1500} {
				var got []string
				pos := prefix
				for {
					page, next, err := List(input, pos, limit)
					if err != nil {
						t.Fatal(err)
					}
					if (limit > 0 && len(page) > limit) || (limit == 0 && len(page) > 1024) || (limit < 0 && next != "") {
						t.Fatalf("n=%d, prefix=%q, limit=%d, returned %d names, next=%q", n, prefix, limit, len(page), next)
					}
					got = append(got, page...)
					if next == "" {
						break
					}
					if len(page) == 0 || next == pos || len(got) >= len(want) {
						t.Fatalf("bad continuation %q", next)
					}
					pos = next
				}
				if !slices.Equal(got, want) {
					t.Fatalf("n=%d, prefix=%q, limit=%d, got %d names, want %d", n, prefix, limit, len(got), len(want))
				}
			}
		}
	}
}

func TestListCursor(t *testing.T) {
	for _, cursor := range []string{"~", "item~?", "item~a", "a~a~a"} {
		if _, _, err := List([]string{"item"}, cursor, 1); err == nil {
			t.Errorf("accepted invalid cursor %q", cursor)
		}
	}
	if _, _, err := List([]string{"item", "item"}, "", 1); err == nil {
		t.Error("accepted repeated page boundary")
	}
	_, next, err := List([]string{"a1", "a2", "a3", "b1"}, "a", 1)
	if err != nil || next == "" {
		t.Fatal("missing continuation")
	}
	// A concurrent removal of the start key must not skip its successor.
	got, more, err := List([]string{"a1", "a3", "b1"}, next, 1)
	if err != nil || more != "" || !slices.Equal(got, []string{"a3"}) {
		t.Fatalf("resume returned %v %q %v", got, more, err)
	}
}
