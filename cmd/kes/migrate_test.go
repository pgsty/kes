// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	server "github.com/minio/kes"
	"github.com/minio/kms-go/kms"
	"github.com/minio/kms-go/kms/cmds"
)

func runMigrate(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	argv := append([]string{"-test.run=^TestMigrateCLI$", "--", "migrate"}, args...)
	cmd := exec.CommandContext(ctx, os.Args[0], argv...)
	cmd.Env = append(os.Environ(), "KES_TEST_MIGRATE=1")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("migration timed out: %v\n%s", ctx.Err(), out)
	}
	return string(out), err
}

func migrationConfig(t *testing.T, keyDir string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kes.yml")
	config := fmt.Sprintf("admin:\n  identity: %s\ntls:\n  key: unused.key\n  cert: unused.cert\nkeystore:\n  fs:\n    path: %q\n", strings.Repeat("a", 64), keyDir)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMigrateCLI(t *testing.T) {
	// Run the command in a subprocess because CLI errors call os.Exit.
	if os.Getenv("KES_TEST_MIGRATE") == "1" {
		os.Args = append(os.Args[:1], os.Args[slices.Index(os.Args, "--")+1:]...)
		main()
		return
	}

	const total = 1100
	src := t.TempDir()
	from := migrationConfig(t, src)
	record := func(i int) []byte {
		key := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%032d", i)))
		return fmt.Appendf(nil, `{"bytes":%q}`, key)
	}
	for i := range total {
		if err := os.WriteFile(filepath.Join(src, fmt.Sprintf("item%04d", i)), record(i), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name    string
		pattern string
		first   int
	}{
		{"all", "", 0},
		{"across page boundary", "item10??", 1000},
		{"last page", "item109*", 1090},
		{"no matches", "other*", total},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			args := []string{"--from", from, "--to", migrationConfig(t, dst)}
			if tc.pattern != "" {
				args = append(args, tc.pattern)
			}
			out, err := runMigrate(t, args...)
			if err != nil {
				t.Fatalf("migration failed: %v\n%s", err, out)
			}
			entries, err := os.ReadDir(dst)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != total-tc.first {
				t.Fatalf("copied %d keys, want %d\n%s", len(entries), total-tc.first, out)
			}
			for i, entry := range entries {
				name := fmt.Sprintf("item%04d", tc.first+i)
				if entry.Name() != name {
					t.Fatalf("key %d: got %q, want %q", i, entry.Name(), name)
				}
				got, err := os.ReadFile(filepath.Join(dst, name))
				if err != nil || !bytes.Equal(got, record(tc.first+i)) {
					t.Fatalf("incorrect copy of %q: %v", name, err)
				}
			}
		})
	}

	missing := filepath.Join(t.TempDir(), "missing")
	empty := t.TempDir()
	damaged := t.TempDir()
	if err := os.WriteFile(filepath.Join(damaged, "item1099"), []byte("CgA="), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(empty, "item1099"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, source string
		args         []string
		wantErr      bool
		wantRecord   int
	}{
		{"missing source", migrationConfig(t, missing), nil, true, 0},
		{"invalid pattern", from, []string{"["}, true, 0},
		{"existing destination", from, []string{"item109*"}, true, 0},
		{"empty source record", migrationConfig(t, empty), []string{"--force"}, true, 0},
		{"incomplete binary source", migrationConfig(t, damaged), []string{"--force"}, true, 0},
		{"merge", from, []string{"--merge", "item1099"}, false, 0},
		{"force", from, []string{"--force", "item1099"}, false, 1099},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			target := filepath.Join(dst, "item1099")
			if err := os.WriteFile(target, record(0), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--from", tc.source, "--to", migrationConfig(t, dst)}
			out, err := runMigrate(t, append(args, tc.args...)...)
			if tc.wantErr {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.Contains(out, "success") || strings.Contains(out, "succeeded") {
					t.Fatalf("expected migration failure, got %v\n%s", err, out)
				}
			} else if err != nil {
				t.Fatalf("migration failed: %v\n%s", err, out)
			}
			if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, record(tc.wantRecord)) {
				t.Fatalf("incorrect destination key: %v", err)
			}
		})
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing source should not be created: %v", err)
	}
}

type migrationSource struct {
	server.KeyStore
	names []string
	next  string
	err   error
}

func (s migrationSource) List(context.Context, string, int) ([]string, string, error) {
	return s.names, s.next, s.err
}

func TestMigrationKeysRejectIncompleteListing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		src  migrationSource
		want error
	}{
		{"partial result", t.Context(), migrationSource{names: []string{"a"}, next: "more"}, nil},
		{"empty page", t.Context(), migrationSource{next: "more"}, nil},
		{"backend EOF", t.Context(), migrationSource{err: io.EOF}, io.EOF},
		{"listing error", t.Context(), migrationSource{names: []string{"a"}, err: io.ErrUnexpectedEOF}, io.ErrUnexpectedEOF},
		{"canceled", ctx, migrationSource{names: []string{"a"}}, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names, err := migrationKeys(tc.ctx, tc.src, "*")
			if len(names) != 0 || err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("expected listing failure, got %q, %v", names, err)
			}
		})
	}
}

func TestMigrateToKMS(t *testing.T) {
	// Encode the API key in the k1 format accepted by kms-go v0.5.0.
	seed := bytes.Repeat([]byte{1}, ed25519.SeedSize)
	apiKey := "k1:" + base64.RawURLEncoding.EncodeToString(seed)
	publicKey := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	keyBytes := bytes.Repeat([]byte{2}, 32)
	keyName := "migration-key"

	dir := t.TempDir()
	keyDir := filepath.Join(dir, "keys")
	if err := os.Mkdir(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	storedKey, err := json.Marshal(struct {
		Bytes []byte `json:"bytes"`
	}{Bytes: keyBytes})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, keyName), storedKey, 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := migrationConfig(t, keyDir)

	var imported atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerKey, ok := r.TLS.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
		if !ok || !bytes.Equal(peerKey, publicKey) {
			t.Error("migration changed the API key's TLS identity")
			http.Error(w, "wrong identity", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/kms/test-enclave" {
			t.Errorf("unexpected migration endpoint: %s %s", r.Method, r.URL.Path)
			http.Error(w, "wrong endpoint", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			http.Error(w, "unreadable request", http.StatusBadRequest)
			return
		}
		var request kms.ImportKeyRequest
		remaining, err := cmds.Decode(body, cmds.KeyImport, &request)
		if err != nil || len(remaining) != 0 || request.Name != keyName || request.Type != kms.AES256 || !bytes.Equal(request.Key, keyBytes) {
			t.Errorf("incorrect key import: decode error=%v, remaining=%d, name=%q, type=%v", err, len(remaining), request.Name, request.Type)
			http.Error(w, "wrong key import", http.StatusBadRequest)
			return
		}
		imported.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()

	output, err := runMigrate(t,
		"--from", configPath, "--server", server.URL, "--enclave", "test-enclave", "--api-key", apiKey, "--insecure")
	if err != nil {
		t.Fatalf("migration failed: %v\n%s", err, output)
	}
	if got := imported.Load(); got != 1 {
		t.Fatalf("expected one imported key, got %d", got)
	}
	if remaining, err := os.ReadFile(filepath.Join(keyDir, keyName)); err != nil || !bytes.Equal(remaining, storedKey) {
		t.Fatalf("migration changed the source key: %v", err)
	}
}
