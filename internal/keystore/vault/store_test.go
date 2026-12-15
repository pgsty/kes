// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package vault

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	vaultapi "github.com/hashicorp/vault/api"
	sdk "github.com/minio/kms-go/kes"
)

func testKV(t *testing.T, handler http.HandlerFunc) *Store {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cfg := vaultapi.DefaultConfig()
	cfg.Address = srv.URL
	cfg.MaxRetries = 0
	c, err := vaultapi.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &Store{client: &client{Client: c}, config: &Config{Engine: "kv", APIVersion: APIv2}}
}

func TestListEmptyPrefix(t *testing.T) {
	for _, tc := range []struct {
		code  int
		body  string
		empty bool
	}{
		{404, `{"errors":[]}`, true},
		{404, `{"errors":["no handler for route"]}`, false},
		{404, `{"warnings":["wrong API version"]}`, false},
		{404, "not found", false},
		{403, `{"errors":[]}`, false},
		{200, `{"data":{"keys":[42]}}`, false},
	} {
		store := testKV(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.body)
		})
		keys, next, err := store.List(t.Context(), "", -1)
		if (err == nil) != tc.empty || len(keys) != 0 || next != "" {
			t.Errorf("list %d %s: %v %q %v", tc.code, tc.body, keys, next, err)
		}
	}
}

func TestCreateConflict(t *testing.T) {
	const mismatch = "check-and-set parameter did not match the current version"
	for _, tc := range []struct {
		message, value string
		exists         bool
	}{
		{mismatch, "winner", true},
		{mismatch, "", false},
		{"bad request", "winner", false},
	} {
		store := testKV(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPut:
				var data struct {
					Options map[string]int `json:"options"`
				}
				if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
					t.Error(err)
				}
				if cas, ok := data.Options["cas"]; !ok || cas != 0 {
					t.Error("missing create-only CAS")
				}
				w.WriteHeader(400)
				_, _ = fmt.Fprintf(w, `{"errors":[%q]}`, tc.message)
			case r.URL.Query().Get("version") == "1":
				_, _ = fmt.Fprintf(w, `{"data":{"data":{"k":%q}}}`, tc.value)
			default:
				w.WriteHeader(404)
				_, _ = io.WriteString(w, `{"errors":[]}`)
			}
		})
		err := store.Create(t.Context(), "k", []byte("loser"))
		if err == nil || errors.Is(err, sdk.ErrKeyExists) != tc.exists {
			t.Errorf("conflict %+v: %v", tc, err)
		}
	}
}

func TestTransitAfterRotation(t *testing.T) {
	for _, v := range []string{"vault:v0:x", "vault:v1:", "vault:v:x", "vault:v2", "vault:v-1:x", "vault:v01:x", "other:v2:x"} {
		if transitCiphertext(v) {
			t.Errorf("accepted invalid ciphertext %q", v)
		}
	}
	for _, v := range []string{"vault:v1:abc", "vault:v2:def", "vault:v105:ghi"} {
		store := testKV(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/transit/encrypt/wrap":
				_, _ = fmt.Fprintf(w, `{"data":{"ciphertext":%q}}`, v)
			case "/v1/transit/decrypt/wrap":
				var data map[string]string
				if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data["ciphertext"] != v {
					t.Errorf("decrypt: %v %v", data, err)
				}
				_, _ = io.WriteString(w, `{"data":{"plaintext":"a2V5"}}`)
			case "/v1/kv/data/k":
				switch {
				case r.Method == http.MethodPut:
					var data struct {
						Data map[string]string `json:"data"`
					}
					if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data.Data["k"] != v {
						t.Errorf("put: %v %v", data, err)
					}
					w.WriteHeader(200)
				case r.URL.Query().Get("version") == "1":
					_, _ = fmt.Fprintf(w, `{"data":{"data":{"k":%q}}}`, v)
				default:
					w.WriteHeader(404)
					_, _ = io.WriteString(w, `{"errors":[]}`)
				}
			default:
				t.Errorf("unexpected route %s", r.URL.Path)
				w.WriteHeader(404)
			}
		})
		store.config.Transit = &Transit{Engine: "transit", KeyName: "wrap"}
		if err := store.Create(t.Context(), "k", []byte("key")); err != nil {
			t.Fatal(err)
		}
		if value, err := store.Get(t.Context(), "k"); err != nil || string(value) != "key" {
			t.Errorf("read %q: %v", value, err)
		}
	}
}

func TestStatusRefreshesSealedState(t *testing.T) {
	for _, sealed := range []bool{true, false} {
		store := testKV(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/sys/health" {
				_, _ = fmt.Fprintf(w, `{"initialized":true,"sealed":%t}`, sealed)
				return
			}
			if sealed {
				t.Error("list reached a sealed store")
			}
			_, _ = io.WriteString(w, `{"data":{"keys":["current"]}}`)
		})
		// The last background poll observed the previous state.
		store.client.sealed.Store(!sealed)
		if _, err := store.Status(t.Context()); (err != nil) != sealed {
			t.Fatalf("sealed=%t: status: %v", sealed, err)
		}
		keys, _, err := store.List(t.Context(), "", -1)
		if sealed && !errors.Is(err, errSealed) {
			t.Errorf("list after seal: %v", err)
		}
		if !sealed && (err != nil || len(keys) != 1 || keys[0] != "current") {
			t.Errorf("first list after unseal: %v %v", keys, err)
		}
	}
}
