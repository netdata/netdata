//go:build !windows

// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"net"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func TestRPCClient_UnixSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "rpc.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	var requests []rpcRequest
	srv := httptest.NewUnstartedServer(rpcHandler(&requests, 0, string(dataGetAllProcessInfo)))
	require.NoError(t, srv.Listener.Close())
	srv.Listener = listener
	srv.Start()
	t.Cleanup(srv.Close)
	socketURL := &url.URL{
		Scheme: "unix",
		Path:   socket,
	}

	// A proxy does not apply to a socket on this host.
	client, err := newRPCClient(t.Context(), socketURL, web.ClientConfig{
		ProxyURL:      "http://proxy.test:3128",
		ProxyUsername: "job",
		ProxyPassword: "secret",
	})
	require.NoError(t, err)
	t.Cleanup(client.closeIdleConnections)
	processes, err := client.getAllProcessInfo(t.Context())

	require.NoError(t, err)
	assert.Len(t, processes, 6)
	assert.Equal(t, []rpcRequest{getAllProcessInfoRequest("/RPC2", "")}, requests)

	_, err = newRPCClient(t.Context(), socketURL, web.ClientConfig{
		ForceHTTP2: true,
	})
	assert.EqualError(t, err, "'force_http2' is not supported with a Unix socket")
}
