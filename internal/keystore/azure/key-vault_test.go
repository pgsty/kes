// Copyright 2024 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package azure

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

var (
	prefix  = fmt.Sprintf("%04d-", rand.Intn(10000))
	keyName = fmt.Sprintf("%skey", prefix)
)

func TestGetExistingKey(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("api-version"); got != "2025-07-01" {
			t.Errorf("Key Vault API version = %q, want 2025-07-01", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/secrets/key/versions":
			_, _ = io.WriteString(w, `{"value":[
				{"id":"https://vault.example/secrets/key/new","attributes":{"created":2}},
				{"id":"https://vault.example/secrets/key/old","attributes":{"created":1}}
			]}`)
		case "/secrets/key/old":
			_, _ = io.WriteString(w, `{"value":"original key","attributes":{"enabled":true}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	store, err := connect(server.URL, &fake.TokenCredential{}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	value, err := store.Get(t.Context(), "key")
	if err != nil || string(value) != "original key" {
		t.Fatalf("Get existing key = %q, %v", value, err)
	}
}

func TestConnectWithCredentials(t *testing.T) {
	EndPoint := os.Getenv("EndPoint")
	if EndPoint == "" {
		t.Skip("Skipping test due to missing Keyvault endpoint")
	}

	c, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		t.Fatalf("unable to determine Azure credentials: %v", err)
	}

	c1, err := ConnectWithCredentials(EndPoint, c)
	if err != nil {
		return
	}

	ctx := context.Background()

	// create key
	keyValue := time.Now().Format(time.RFC3339Nano)
	err = c1.Create(ctx, keyName, []byte(keyValue))
	if err != nil {
		t.Fatalf("error creating key: %s", err)
	}

	// delete key upon termination
	defer c1.Delete(ctx, keyName)

	// fetch key and check if the value is correct
	data, err := c1.Get(ctx, keyName)
	if err != nil {
		t.Fatalf("error fetching key: %v", err)
	}
	if string(data) != keyValue {
		t.Fatalf("got %q, but expected %q", string(data), keyValue)
	}

	// list keys
	list, next, err := c1.List(ctx, prefix, 25)
	if err != nil {
		t.Fatalf("error listing keys: %v", err)
	}
	if len(list) != 1 || next != "" {
		t.Log("got the following keys:\n")
		for _, key := range list {
			t.Logf("- %s", key)
			t.Fatalf("got %d keys, but only expected key %q", len(list), keyName)
		}
	}
	if list[0] != keyName {
		t.Fatalf("got key %q, but expected key %q", list[0], keyName)
	}

	// delete the key
	err = c1.Delete(ctx, keyName)
	if err != nil {
		t.Fatalf("error deleting key: %v", err)
	}

	// recreate the key (deleted secret should be purged automatically)
	keyValue = time.Now().Format(time.RFC3339Nano)
	err = c1.Create(ctx, keyName, []byte(keyValue))
	if err != nil {
		t.Fatalf("error (re)creating the key: %v", err)
	}

	// fetch key and check if the value is correct
	data, err = c1.Get(ctx, keyName)
	if err != nil {
		t.Fatalf("error fetching key %q: %v", keyName, err)
	}
	if string(data) != keyValue {
		t.Errorf("Got value %q, but expected value %q", string(data), keyValue)
	}
}
