// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package entrust

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestListPages(t *testing.T) {
	for _, loop := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Token string `json:"next_token"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			switch req.Token {
			case "":
				io.WriteString(w, `{"secrets":[{"name":"expired","expired":true}],"next_token":"opaque1"}`)
			case "opaque1":
				io.WriteString(w, `{"secrets":[{"name":"item2"},{"name":"other"}],"next_token":"opaque2"}`)
			case "opaque2":
				if loop {
					io.WriteString(w, `{"next_token":"opaque1"}`)
					return
				}
				io.WriteString(w, `{"secrets":[{"name":"item1"}]}`)
			default:
				t.Errorf("unexpected token %q", req.Token)
				http.Error(w, "unexpected token", 400)
			}
		}))
		store := KeyControl{config: &Config{Endpoint: srv.URL}}
		store.token.Store(new(string))
		got, next, err := store.List(t.Context(), "item", -1)
		srv.Close()
		if loop {
			if err == nil || len(got) > 0 {
				t.Fatalf("accepted a token cycle: %v", got)
			}
		} else if err != nil || next != "" || !slices.Equal(got, []string{"item1", "item2"}) {
			t.Fatalf("unexpected listing %v, %q, %v", got, next, err)
		}
	}
}
