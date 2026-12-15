// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package kes

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/kes/internal/api"
)

func TestReloadErrorHandler(t *testing.T) {
	cfg := &Config{}
	s, _ := startServer(t.Context(), cfg)
	defer s.Close()
	next := *cfg
	next.Keys = &MemKeyStore{}
	next.ErrorLog = slog.NewTextHandler(io.Discard, nil)
	old, err := s.Update(&next)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	defer func() {
		if v := recover(); v != nil {
			t.Errorf("first error log after Update panicked: %v", v)
		}
	}()
	s.state.Load().Log.WithGroup("server").With("key", "test").Error("test")
}

func TestConcurrentAuditUpdate(t *testing.T) {
	cfg := &Config{}
	s, _ := startServer(t.Context(), cfg)
	defer s.Close()
	req := &api.Request{Request: httptest.NewRequest(http.MethodPut, "/v1/key/create/sample", nil), Received: time.Now()}
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for i := 0; i < 2000; i++ {
			s.state.Load().Audit.Log("test", 200, req)
		}
	}()
	close(start)
	for i := 0; i < 20; i++ {
		next := *cfg
		next.Keys = &MemKeyStore{}
		next.AuditLog = &discardAudit{}
		old, err := s.Update(&next)
		if err != nil {
			t.Fatal(err)
		}
		old.Close()
	}
	<-done
}

type auditSink struct {
	mu       sync.Mutex
	received []int
}

func (s *auditSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *auditSink) Handle(_ context.Context, r AuditRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received = append(s.received, r.StatusCode)
	return nil
}

func TestKeyAuditAccounting(t *testing.T) {
	ctx := t.Context()
	sink := &auditSink{}
	s, url := startServer(ctx, &Config{AuditLog: sink})
	defer s.Close()
	c := defaultClient(url)
	if err := c.CreateKey(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateKey(ctx, "sample"); err == nil {
		t.Fatal("expected a duplicate")
	}
	d, err := c.GenerateKey(ctx, "sample", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Decrypt(ctx, "sample", d.Ciphertext, nil); err != nil {
		t.Fatal(err)
	}
	m, err := c.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.received) != 4 || sink.received[0] != 200 || sink.received[1] < 400 || sink.received[2] != 200 || sink.received[3] != 200 || m.AuditEvents != uint64(len(sink.received)) {
		t.Errorf("4 operations; events in AuditHandler=%v, audit counter=%d", sink.received, m.AuditEvents)
	}
}

func TestLiveLogs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	srv, url := startServer(ctx, nil)
	defer srv.Close()
	c := defaultClient(url)
	a, err := c.AuditLog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := c.AuditLog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	e, err := c.ErrorLog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if err = c.CreateKey(ctx, "live"); err != nil {
		t.Fatal(err)
	}
	if !a.Next() || !b.Next() || a.Event().StatusCode != 200 || b.Event().APIPath != "/v1/key/create/live" {
		t.Fatalf("audit events: %v, %v", a.Event(), b.Event())
	}
	srv.state.Load().Log.Error("stream test")
	if !e.Next() || !strings.Contains(e.Message(), "stream test") {
		t.Fatalf("error event: %q", e.Message())
	}
	m, err := c.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m.AuditEvents != 1 || m.ErrorEvents != 1 {
		t.Fatalf("counts depend on subscriptions: %+v", m)
	}
}
