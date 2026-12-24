// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMissingBearerFileStopsRequest(t *testing.T) {
	c := New()
	c.BearerTokenFile = filepath.Join(t.TempDir(), "missing-token")

	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	_, err := c.queryAPIVersion(t.Context())
	require.ErrorContains(t, err, "bearer token file")
	require.ErrorContains(t, c.queryAvailableEndpoints(t.Context()), "bearer token file")

	var wg sync.WaitGroup
	var info *nginxInfo
	enabled := true
	queryEndpoint(t.Context(), c, &wg, urlPathAPINginx, &enabled, &info)
	wg.Wait()
	require.Nil(t, info)
	require.True(t, enabled)
}
