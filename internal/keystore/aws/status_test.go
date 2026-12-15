// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package aws

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUnsignedStatusProbe(t *testing.T) {
	for _, code := range []int{403, 503} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
		store := Store{endpoint: srv.URL}
		_, err := store.Status(t.Context())
		srv.Close()
		if code == 403 && err != nil {
			t.Error("unexpected change to unsigned GET")
		}
		if code == 503 && err == nil {
			t.Error("Status returned nil on 503")
		}
	}
}
