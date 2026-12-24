// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollectorRejectedUserDiagnostics(t *testing.T) {
	const marker = "SYNTHETIC_SOURCE_MARKER"
	path := filepath.Join(t.TempDir(), "status.log")
	writeStatus(
		t,
		path,
		"OpenVPN CLIENT LIST\nCommon Name\n"+marker+" invalid,,5,6,Mon Jan 2 15:04:05 2006\nROUTING TABLE\n",
	)
	var output bytes.Buffer
	collector := newTestCollector(t, path, allUsers)
	collector.Logger = logger.NewWithWriter(&output)
	require.NoError(t, collector.Check(t.Context()))
	for range 2 {
		got, err := collecttest.CollectScalarSeries(collector)
		require.NoError(t, err)
		assert.Equal(t, map[string]float64{"active_clients": 1, "bytes_in_total": 5, "bytes_out_total": 6}, got)
	}
	assert.Equal(t, 1, strings.Count(output.String(), "level=warn"))
	assert.NotContains(t, output.String(), marker)
}
