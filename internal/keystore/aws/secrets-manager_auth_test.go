// Copyright 2026 PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the production credential chain through STS and a signed Secrets
// Manager operation. These local protocol fixtures do not certify live AWS.
func TestSecretsManagerRoleCredentials(t *testing.T) {
	for _, mode := range []string{"profile", "web-identity"} {
		t.Run(mode, func(t *testing.T) {
			isolateAWS(t)
			const role = "arn:aws:iam::123456789012:role/kes-test"
			var exchanges atomic.Int32
			sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				exchanges.Add(1)
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				action := "AssumeRole"
				if mode == "web-identity" {
					action = "AssumeRoleWithWebIdentity"
					if r.Form.Get("WebIdentityToken") != "local-identity-token" {
						t.Error("STS did not receive the configured web identity token")
					}
				} else if !strings.Contains(r.Header.Get("Authorization"), "Credential=source/") {
					t.Error("AssumeRole did not use the source profile")
				}
				if r.Form.Get("Action") != action || r.Form.Get("RoleArn") != role || r.Form.Get("RoleSessionName") != "kes-session" {
					t.Errorf("unexpected STS request: %v", r.Form)
				}
				w.Header().Set("Content-Type", "text/xml")
				_, _ = fmt.Fprintf(w, `<%sResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><%sResult><Credentials><AccessKeyId>assumed</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>role-token</SessionToken><Expiration>%s</Expiration></Credentials><AssumedRoleUser><Arn>arn:aws:sts::123456789012:assumed-role/kes-test/kes-session</Arn><AssumedRoleId>local:kes-session</AssumedRoleId></AssumedRoleUser></%sResult></%sResponse>`, action, action, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), action, action)
			}))
			t.Cleanup(sts.Close)
			t.Setenv("AWS_ENDPOINT_URL_STS", sts.URL)
			if mode == "profile" {
				t.Setenv("AWS_PROFILE", "role")
				content := "[role]\nrole_arn = " + role + "\nsource_profile = source\nrole_session_name = kes-session\n[source]\naws_access_key_id = source\naws_secret_access_key = secret\n"
				if err := os.WriteFile(os.Getenv("AWS_SHARED_CREDENTIALS_FILE"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				file := filepath.Join(t.TempDir(), "token")
				if err := os.WriteFile(file, []byte("local-identity-token"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", file)
				t.Setenv("AWS_ROLE_ARN", role)
				t.Setenv("AWS_ROLE_SESSION_NAME", "kes-session")
			}
			server := secretsServer(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.Header.Get("Authorization"), "Credential=assumed/") || r.Header.Get("X-Amz-Security-Token") != "role-token" {
					t.Error("Secrets Manager did not use the assumed role")
				}
				_, _ = io.WriteString(w, `{"SecretString":"role-value"}`)
			})
			cfg := testConfig(server.URL)
			cfg.Login = Credentials{}
			store := connectStore(t, cfg)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for range 2 {
				value, err := store.Get(ctx, "key")
				if err != nil || string(value) != "role-value" {
					t.Fatalf("Get with %s role: %q, %v", mode, value, err)
				}
			}
			if exchanges.Load() != 1 {
				t.Fatalf("role credentials were not cached: %d STS requests", exchanges.Load())
			}
		})
	}
}

func TestSecretsManagerRetries(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		failures   int32
		status     int
		wantCalls  int32
		wantError  bool
	}{
		{"transient", "InternalServiceError", 1, http.StatusInternalServerError, 2, false},
		{"throttled", "ThrottlingException", 1, http.StatusBadRequest, 2, false},
		{"exhausted", "InternalServiceError", 3, http.StatusInternalServerError, 3, true},
		{"denied", "AccessDeniedException", 3, http.StatusBadRequest, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateAWS(t)
			t.Setenv("AWS_MAX_ATTEMPTS", "3")
			var calls atomic.Int32
			var requestToken string
			server := secretsServer(t, func(w http.ResponseWriter, r *http.Request) {
				var input struct{ Name, SecretString, ClientRequestToken string }
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
				}
				n := calls.Add(1)
				if n == 1 {
					requestToken = input.ClientRequestToken
				}
				if input.Name != "retry-key" || input.SecretString != "original" || requestToken == "" || requestToken != input.ClientRequestToken {
					t.Error("retry changed the secret or idempotency token")
				}
				if n <= tc.failures {
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]string{"__type": tc.code, "Message": "local failure"})
					return
				}
				_, _ = io.WriteString(w, `{}`)
			})
			store := connectStore(t, testConfig(server.URL))
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			err := store.Create(ctx, "retry-key", []byte("original"))
			if (err != nil) != tc.wantError || calls.Load() != tc.wantCalls {
				t.Fatalf("Create: %v, attempts %d; want error %v, attempts %d", err, calls.Load(), tc.wantError, tc.wantCalls)
			}
		})
	}
}

func TestSecretsManagerInFlightCancellation(t *testing.T) {
	isolateAWS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	server := secretsServer(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("request remained active after cancellation")
		}
	})
	store := connectStore(t, testConfig(server.URL))
	_, err := store.Get(ctx, "key")
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Fatalf("Get: %v, attempts %d; want context cancellation after one request", err, calls.Load())
	}
}

func TestSecretsManagerConfiguredEndpointRequest(t *testing.T) {
	isolateAWS(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("SDK endpoint environment override redirected the configured store")
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(other.Close)
	t.Setenv("AWS_ENDPOINT_URL", other.URL)
	t.Setenv("AWS_ENDPOINT_URL_SECRETS_MANAGER", other.URL)
	t.Setenv("AWS_USE_FIPS_ENDPOINT", "true")
	t.Setenv("AWS_USE_DUALSTACK_ENDPOINT", "true")
	var calls atomic.Int32
	server := secretsServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/custom" || r.Header.Get("X-Amz-Target") != "secretsmanager.GetSecretValue" || !strings.Contains(r.Header.Get("Authorization"), "/us-east-2/secretsmanager/aws4_request") {
			t.Error("configured endpoint path, operation or signing region changed")
		}
		_, _ = io.WriteString(w, `{"SecretString":"endpoint-value"}`)
	})
	store := connectStore(t, testConfig(server.URL+"/custom"))
	value, err := store.Get(context.Background(), "key")
	if err != nil || string(value) != "endpoint-value" || calls.Load() != 1 {
		t.Fatalf("Get at configured endpoint: %q, %v, calls %d", value, err, calls.Load())
	}
}
