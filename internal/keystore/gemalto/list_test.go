// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package gemalto

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestListEnd(t *testing.T) {
	for _, empty := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("skip") {
			case "0":
				io.WriteString(w, `{"skip":0,"total":2,"resources":[{"name":"a"}]}`)
			case "1":
				if empty {
					io.WriteString(w, `{"skip":1,"total":2,"resources":[]}`)
					return
				}
				io.WriteString(w, `{"skip":1,"total":2,"resources":[{"name":"b"}]}`)
			default:
				t.Error("request past last page")
				http.Error(w, "unexpected offset", 400)
			}
		}))
		store := Store{config: Config{Endpoint: srv.URL}, client: &client{}}
		got, next, err := store.List(t.Context(), "", -1)
		srv.Close()
		if empty {
			if err == nil || len(got) > 0 {
				t.Fatalf("accepted truncated response: %v", got)
			}
		} else if err != nil || next != "" || !slices.Equal(got, []string{"a", "b"}) {
			t.Fatalf("unexpected listing %v, %q, %v", got, next, err)
		}
	}
}
