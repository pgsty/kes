// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/minio/kms-go/kes"
)

func TestKeyListJSON(t *testing.T) {
	if os.Getenv("KES_TEST_LIST_JSON") == "1" {
		keyCmd([]string{"key", "ls", "--json", "--insecure", "item1099"})
		os.Exit(0) // Keep the test runner's PASS line off stdout.
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/key/list/item1099" {
			t.Errorf("unexpected list path %q", r.URL.Path)
		}
		io.WriteString(w, `{"names":["item1099"]}`)
	}))
	defer server.Close()
	key, err := kes.GenerateAPIKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKeyListJSON$")
	cmd.Env = append(os.Environ(), "KES_TEST_LIST_JSON=1", "MINIO_KES_SERVER="+server.URL,
		"MINIO_KES_API_KEY="+key.String(), "MINIO_KES_KEY_FILE=", "MINIO_KES_CERT_FILE=")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	if err := json.Unmarshal(out, &names); err != nil || !slices.Equal(names, []string{"item1099"}) {
		t.Fatalf("expected one JSON array, got %q: %v", out, err)
	}
}
