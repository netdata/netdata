// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestMissingBearerFileStopsRequest(t *testing.T) {
	c := newTestCollector(t, func(http.ResponseWriter, *http.Request) {
		t.Error("sent a request without the configured bearer token")
	})

	// Exercise the request-time read without requiring an installed credential reader.
	c.BearerTokenFile = filepath.Join(t.TempDir(), "missing-token")
	require.ErrorContains(t, c.Check(t.Context()), "bearer token file")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "bearer token file")
	require.ErrorContains(t, c.Init(t.Context()), "bearer token file")
}
