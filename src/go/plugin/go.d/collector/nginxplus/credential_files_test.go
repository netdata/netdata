// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMissingBearerFileStopsRequest(t *testing.T) {
	c, api := newTestCollector(t)
	c.BearerTokenFile = filepath.Join(t.TempDir(), "missing-token")

	require.NoError(t, c.Init(t.Context()), "the file can appear later")
	require.ErrorContains(t, c.Check(t.Context()), "bearer token file")
	require.Zero(t, api.calls(urlPathAPI))
}
