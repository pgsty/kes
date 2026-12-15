// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package cache

import "testing"

func TestMapZeroValue(t *testing.T) {
	t.Run("Get", func(t *testing.T) {
		var cache Map[int, string]
		if v, ok := cache.Get(0); ok {
			t.Fatalf("Empty Map contains value: %v", v)
		}
	})
	t.Run("Delete", func(t *testing.T) {
		var cache Map[int, string]
		if cache.Delete(0) {
			t.Fatal("Empty Map contains value")
		}
	})
	t.Run("DeleteAll", func(*testing.T) {
		var cache Map[int, string]
		cache.DeleteAll() // Check whether this panics for an empty Map
	})
	t.Run("DeleteFunc", func(*testing.T) {
		var cache Map[int, string]
		cache.DeleteFunc(func(_ int, _ string) bool { return true }) // Check whether this panics for an empty Map
	})
	t.Run("Set", func(t *testing.T) {
		var cache Map[int, string]
		if !cache.Set(0, "Hello") {
			t.Fatal("Failed to insert value into empty Map")
		}
	})
	t.Run("Add", func(t *testing.T) {
		var cache Map[int, string]
		if !cache.Add(0, "Hello") {
			t.Fatal("Failed to add value to empty Map")
		}
		if cache.Add(0, "World") {
			t.Fatal("Added the same key to an empty Map twice")
		}
	})
}

func TestMapCapacity(t *testing.T) {
	const Cap = 3

	c := NewMap[int, string](Cap)
	if !c.Add(0, "Hello") {
		t.Fatalf("Failed to add '%d'", 0)
	}
	if !c.Add(1, "World") {
		t.Fatalf("Failed to add '%d'", 1)
	}
	if !c.Add(2, "!") {
		t.Fatalf("Failed to add '%d'", 2)
	}
	if c.Add(3, "") {
		t.Fatalf("Added more than '%d' keys to Map", Cap)
	}
	if c.Set(3, "") {
		t.Fatalf("Added more than '%d' keys to Map", Cap)
	}
	if !c.Set(2, "") {
		t.Fatalf("Failed to replace existing entry even though capacity limited has been reached")
	}

	if !c.Delete(2) {
		t.Fatalf("Failed to delete '%d'", 2)
	}
	if !c.Add(3, "") {
		t.Fatalf("Failed to add '%d'", 3)
	}
}
