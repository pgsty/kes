// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package kes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/minio/kes/internal/keystore"
)

type probeStore struct {
	MemKeyStore
	err error
}

func (s *probeStore) Status(context.Context) (KeyStoreState, error) {
	return KeyStoreState{Latency: 42*time.Millisecond + 13*time.Microsecond}, s.err
}

func TestStatusWithSDK(t *testing.T) {
	unavailable := errors.New("unavailable")
	for _, tc := range []struct {
		err                  error
		reachable, available bool
		latency              time.Duration
	}{
		{nil, true, true, 42*time.Millisecond + 13*time.Microsecond},
		{unavailable, true, false, 0},
		{&keystore.ErrUnreachable{Err: unavailable}, false, false, 0},
	} {
		srv, url := startServer(t.Context(), &Config{Keys: &probeStore{err: tc.err}})
		st, err := defaultClient(url).Status(t.Context())
		srv.Close()
		if err != nil || st.KeyStoreReachable != tc.reachable || st.KeystoreAvailable != tc.available || st.KeyStoreLatency != tc.latency {
			t.Errorf("probe %v: status=%+v err=%v", tc.err, st, err)
		}
	}
}
