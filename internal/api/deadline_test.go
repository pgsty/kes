// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRequestContextDeadline(t *testing.T) {
	result := make(chan bool, 1)
	ro := Route{Method: "GET", Path: "/test", Timeout: 25 * time.Millisecond, Auth: InsecureSkipVerify, Handler: HandlerFunc(func(w *Response, r *Request) {
		select {
		case <-r.Context().Done():
			result <- true
		case <-time.After(125 * time.Millisecond):
			result <- false
		}
		w.Reply(200)
	})}
	srv := httptest.NewServer(ro)
	defer srv.Close()
	res, _ := http.Get(srv.URL + "/test")
	if res != nil {
		res.Body.Close()
	}
	select {
	case done := <-result:
		if !done {
			t.Error("25ms write deadline; handler Context still active after 125ms")
		}
	case <-time.After(time.Second):
		t.Fatal("no handler result")
	}
}
