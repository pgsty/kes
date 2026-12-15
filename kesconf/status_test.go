// Copyright 2026 - PGSTY contributors.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package kesconf

import (
	"strings"
	"testing"
)

func TestRejectNegativeStatusPing(t *testing.T) {
	const document = `version: v1
admin:
  identity: IDENTITY
tls:
  key: unused
  cert: unused
keystore:
  vault:
    endpoint: http://127.0.0.1:8200
    approle:
      id: fixture
      secret: fixture
    status:
      ping: -1s
`
	_, err := ReadFrom(strings.NewReader(strings.Replace(document, "IDENTITY", strings.Repeat("a", 64), 1)))
	if err == nil {
		t.Error("negative status.ping accepted")
	}
}
