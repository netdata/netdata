// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportDiagnosticsDoNotExposeContent(t *testing.T) {
	const marker = "private_report_marker"

	var output bytes.Buffer
	c := New()
	c.ReportsDir = t.TempDir()
	writeReport(t, c, ".rtreport", "BPS_IN: 1, "+marker+", BPS_OUT: "+marker+"\n")
	c.Logger = logger.NewWithWriter(&output)
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, collectCycle(t.Context(), c))
	assert.EqualValues(t, 8, samples(c)["report_bps_in"])

	writeReport(t, c, ".rtreport", "BPS_IN: "+marker+"\n")
	for _, err := range []error{c.Check(t.Context()), collectCycle(t.Context(), c)} {
		require.ErrorContains(t, err, "not a litespeed report")
		collecttest.AssertErrorOmits(t, err, marker)
	}
	assert.Contains(t, output.String(), "missing colon")
	assert.Contains(t, output.String(), "invalid value")
	assert.NotContains(t, output.String(), marker)
}

func BenchmarkCollectReport(b *testing.B) {
	filename := filepath.Join(b.TempDir(), ".rtreport")
	require.NoError(b, os.WriteFile(filename, []byte("BPS_IN: 1, BPS_OUT: 2\nPLAINCONN: 3, AVAILCONN: 4\n"), 0600))
	c := New()
	c.Logger.Mute()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		totals := newReportTotals()
		if err := c.collectReport(&totals, filename); err != nil {
			b.Fatal(err)
		}
	}
}
