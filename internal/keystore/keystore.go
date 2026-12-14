// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package keystore

import (
	"encoding/base64"
	"errors"
	"slices"
	"strings"
)

// PageSize bounds HTTP listings, independent of the store's all-keys mode.
const PageSize = 1024

// ListStart decodes the filter and the inclusive lower bound of a listing.
// A continuation retains the literal prefix for path-scoped policies. Only
// the suffix is encoded, so a cursor cannot move outside its prefix. The
// separator is outside the KES name alphabet and survives SDK path escaping.
func ListStart(cursor string) (prefix, start string, err error) {
	prefix, suffix, ok := strings.Cut(cursor, "~")
	if !ok {
		return prefix, prefix, nil
	}
	rest, err := base64.RawURLEncoding.Strict().DecodeString(suffix)
	if err != nil || len(rest) == 0 {
		return "", "", errors.New("invalid key listing cursor")
	}
	return prefix, prefix + string(rest), nil
}

// List sorts names in place. The first call takes a prefix, subsequent
// calls take the returned opaque cursor. A negative limit means all matches.
func List(names []string, cursor string, n int) ([]string, string, error) {
	prefix, start, err := ListStart(cursor)
	if err != nil {
		return nil, "", err
	}
	if n == 0 {
		n = PageSize
	}
	slices.Sort(names)
	i, _ := slices.BinarySearch(names, start)
	names = names[i:]
	for j, name := range names {
		if !strings.HasPrefix(name, prefix) {
			return names[:j], "", nil
		}
		if j > 0 && name == names[j-1] {
			return nil, "", errors.New("duplicate key in listing")
		}
		if j == n {
			suffix := base64.RawURLEncoding.EncodeToString([]byte(name[len(prefix):]))
			return names[:j], prefix + "~" + suffix, nil
		}
	}
	return names, "", nil
}

// ErrUnreachable is an error that indicates that the
// Store is not reachable - for example due to a
// a network error.
type ErrUnreachable struct {
	Err error
}

func (e *ErrUnreachable) Error() string {
	if e.Err == nil {
		return "kes: keystore unreachable"
	}
	return "kes: keystore unreachable: " + e.Err.Error()
}

// IsUnreachable reports whether err is an Unreachable
// error. If IsUnreachable returns true it returns err
// as Unreachable error.
func IsUnreachable(err error) (*ErrUnreachable, bool) {
	var u *ErrUnreachable
	if errors.As(err, &u) {
		return u, true
	}
	return nil, false
}
