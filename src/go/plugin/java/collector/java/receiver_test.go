// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestReceiverAuthenticatesBeforeDecodeAndBindsIdentity(t *testing.T) {
	c := New(RuntimeConfig{})
	c.LiveInstrumentation = true
	a := attempt{
		Process: protocol.Process{
			PID:         42,
			StartTime:   1,
			BootID:      "test",
			Application: fixtureApplication,
		},
		Token: strings.Repeat("a", 64),
	}
	c.restore(a)
	malformed := []byte("bad protobuf")
	assert.Equal(t, http.StatusUnauthorized, sendExport(t, c, "", malformed).Code)
	assert.Equal(t, http.StatusUnauthorized, sendExport(t, c, strings.Repeat("b", 64), malformed).Code)
	forged := encodeExport(t, readExport(t, fixtureInstance, fixtureApplication))
	assert.Equal(
		t,
		http.StatusForbidden,
		sendExport(t, c, a.Token, forged).Code,
		"another process identity cannot be forged by an admitted application",
	)
	c.revoke(a.Process.Instance())
	assert.Equal(t, http.StatusUnauthorized, sendExport(t, c, a.Token, forged).Code)
}
