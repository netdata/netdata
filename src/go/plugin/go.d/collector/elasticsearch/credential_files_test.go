// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestMissingBearerFileStopsScrapes(t *testing.T) {
	for _, clusterMode := range []bool{false, true} {
		c := New()
		c.ClusterMode = clusterMode
		c.CollectIndicesStats = true
		var blocked atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if blocked.Load() {
				t.Error("a request was sent without the configured bearer token")
			}
			switch r.URL.Path {
			case "/":
				_, _ = w.Write(dataVer842Info)
			case urlPathClusterHealth:
				_, _ = w.Write(dataVer842ClusterHealth)
			default:
				_, _ = w.Write([]byte("null"))
			}
		}))
		t.Cleanup(server.Close)
		c.URL = server.URL
		require.NoError(t, c.Init(t.Context()))
		t.Cleanup(func() { c.Cleanup(t.Context()) })
		require.NoError(t, c.Check(t.Context()))

		// After detection each enabled endpoint must still read its credentials before sending.
		blocked.Store(true)
		c.BearerTokenFile = filepath.Join(t.TempDir(), "missing-token")
		_, err := collecttest.CollectScalarSeries(c)
		require.Error(t, err)
	}
}

// An Init error is not retried, so a token file that appears after Netdata starts must fail Check instead.
func TestCollector_MissingBearerTokenFile(t *testing.T) {
	c := New()
	c.BearerTokenFile = filepath.Join(t.TempDir(), "token")

	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	require.ErrorContains(t, c.Check(t.Context()), "bearer token file")
}
