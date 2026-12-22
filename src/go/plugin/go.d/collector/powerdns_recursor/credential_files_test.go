// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// An Init error is not retried, so a token file that appears after Netdata starts must fail Check instead.
func TestCollector_MissingBearerTokenFile(t *testing.T) {
	c := newTestCollector(t, func(http.ResponseWriter, *http.Request) {
		t.Error("sent a request without the configured bearer token")
	})
	c.BearerTokenFile = filepath.Join(t.TempDir(), "token")

	require.NoError(t, c.Init(t.Context()))
	require.ErrorContains(t, c.Check(t.Context()), "bearer token file")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "bearer token file")
}
