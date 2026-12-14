// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package fortanix

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestListOffsets(t *testing.T) {
	for _, loop := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("offset") {
			case "0":
				io.WriteString(w, `[{"name":"k1"},{"name":"k2"}]`)
			case "2":
				if loop {
					io.WriteString(w, `[{"name":"k1"}]`)
					return
				}
				io.WriteString(w, `[{"name":"k3"}]`)
			case "3":
				io.WriteString(w, "[]")
			default:
				t.Error("unexpected offset")
				http.Error(w, "unexpected offset", 400)
			}
		}))
		store := Store{config: Config{Endpoint: srv.URL}}
		got, next, err := store.List(t.Context(), "", -1)
		srv.Close()
		if loop {
			if err == nil || len(got) > 0 {
				t.Fatalf("accepted repeated page: %v", got)
			}
		} else if err != nil || next != "" || !slices.Equal(got, []string{"k1", "k2", "k3"}) {
			t.Fatalf("unexpected listing %v, %q, %v", got, next, err)
		}
	}
}
