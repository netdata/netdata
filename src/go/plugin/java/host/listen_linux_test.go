// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListenReservedNamesMissingCapability(t *testing.T) {
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer busy.Close()
	_, err = listenReserved("tcp4", busy.Addr().String())
	require.ErrorIs(t, err, syscall.EADDRINUSE)
	assert.NotErrorIs(t, err, errNoBindService, "another cause")

	// A port that this test needs only for a moment. The host can allow it to every account.
	listener, err := listenReserved("tcp4", "127.0.0.1:339")
	if err == nil {
		_ = listener.Close()
		t.Skip("this account can open reserved ports")
	}
	if errors.Is(err, os.ErrPermission) {
		require.ErrorIs(t, err, errNoBindService)
	}
}
