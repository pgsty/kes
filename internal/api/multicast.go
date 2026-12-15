// Copyright 2023 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// Multicast sends complete log records to live subscribers. Only the
// subscribing HTTP handler writes to its response. A slow reader loses
// its connection instead of blocking a key operation or growing a queue.
type Multicast struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

// Num returns the number of active log streams.
func (m *Multicast) Num() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.clients)
}

func (m *Multicast) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.clients) == 0 {
		return len(p), nil
	}
	event := bytes.Clone(p)
	for ch := range m.clients {
		select {
		case ch <- event:
		default:
			delete(m.clients, ch)
			close(ch)
		}
	}
	return len(p), nil
}

// Stream sends a JSON line per event. Error logs originate as slog text,
// while audit events already arrive as JSON.
func (m *Multicast) Stream(ctx context.Context, w http.ResponseWriter, text bool) {
	events := make(chan []byte, 64)
	m.mu.Lock()
	if m.clients == nil {
		m.clients = make(map[chan []byte]struct{})
	}
	m.clients[events] = struct{}{}
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.clients, events); m.mu.Unlock() }()

	rc := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	if rc.Flush() != nil {
		return
	}
	enc := json.NewEncoder(w)
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
			var err error
			if text {
				err = enc.Encode(ErrorLogEvent{Message: string(bytes.TrimSuffix(event, []byte("\n")))})
			} else {
				_, err = w.Write(event)
			}
			if err != nil || rc.Flush() != nil {
				return
			}
			_ = rc.SetWriteDeadline(time.Time{})
		}
	}
}
