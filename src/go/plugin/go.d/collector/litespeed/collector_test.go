// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))

	c.ReportsDir = ""
	assert.ErrorContains(t, c.Init(t.Context()), "reports_dir")
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	c := New()
	c.ReportsDir = "testdata"
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq, "Check writes metrics")

	got, err := collectTotals(c)
	require.NoError(t, err)

	// The two fixtures are the reports of two workers with equal readings.
	assert.Equal(t, map[string]float64{
		"report_availconn":                  3804,
		"report_availssl":                   3814,
		"report_bps_in":                     0,
		"report_bps_out":                    240,
		"report_plainconn":                  10,
		"report_private_cache_hits_per_sec": 0,
		"report_pub_cache_hits_per_sec":     0,
		"report_req_per_sec":                1560,
		"report_req_processing":             168,
		"report_ssl_bps_in":                 16,
		"report_ssl_bps_out":                3120,
		"report_sslconn":                    186,
		"report_static_hits_per_sec":        760,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_UnreportedFieldIsAGap(t *testing.T) {
	c := newReportsCollector(t, map[string]string{".rtreport": "BPS_IN: 0\n"})

	got, err := collectTotals(c)
	require.NoError(t, err)

	assert.Zero(t, got["report_bps_in"])
	assert.Len(t, got, len(reportFields))
	for name, value := range got {
		if name != "report_bps_in" {
			assert.Truef(t, math.IsNaN(value), "%s: want a gap, got %v", name, value)
		}
	}
	// The charts of the missing fields exist from the first collection.
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_ReadsOnlyWorkerReports(t *testing.T) {
	const report = "BPS_IN: 1\n"
	c := newReportsCollector(t, map[string]string{
		".rtreport":          report,
		".rtreport.2":        report,
		".rtreport.10":       report,
		".rtreport.tmp":      report, // being written, renamed to .rtreport when complete
		".rtreport.2.tmp":    report,
		".rtreport.json":     `{"bps_in": 1}`, // the "Output JSON reports" setting
		".rtreport.2.json":   `{"bps_in": 1}`,
		".rtreport.json.2":   `{"bps_in": 1}`,
		".rtreport.json.tmp": `{"bps_in": 1}`,
		".status":            "",
	})

	got, err := collectTotals(c)
	require.NoError(t, err)
	assert.EqualValues(t, 3*8, got["report_bps_in"])
}

func TestCollector_Errors(t *testing.T) {
	tests := map[string]struct {
		prepare func(t *testing.T, reportsDir string)
		wantErr string
	}{
		"missing directory": {
			prepare: func(t *testing.T, dir string) { require.NoError(t, os.Remove(dir)) },
			wantErr: "no such file",
		},
		"empty directory": {
			prepare: func(*testing.T, string) {},
			wantErr: "no reports found",
		},
		"unreadable report": {
			prepare: func(t *testing.T, dir string) {
				require.NoError(t, os.Mkdir(filepath.Join(dir, ".rtreport"), 0700))
			},
			wantErr: "is a directory",
		},
		"one worker without server statistics": {
			prepare: func(t *testing.T, dir string) {
				writeReport(t, dir, ".rtreport", "BPS_IN: 1\n")
				writeReport(t, dir, ".rtreport.2", "REQ_RATE [example]: REQ_PER_SEC: 1\n")
			},
			wantErr: "no server statistics",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newReportsCollector(t, nil)
			test.prepare(t, c.ReportsDir)

			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collectTotals(c)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestCollector_Recovery(t *testing.T) {
	c := newReportsCollector(t, map[string]string{".rtreport": "BPS_IN: 2\n"})
	_, err := collectTotals(c)
	require.NoError(t, err)

	writeReport(t, c.ReportsDir, ".rtreport.2", "BPS_IN: broken\n")
	_, err = collectTotals(c)
	require.ErrorContains(t, err, "no server statistics")

	writeReport(t, c.ReportsDir, ".rtreport.2", "BPS_IN: 4\n")
	got, err := collectTotals(c)
	require.NoError(t, err)
	assert.EqualValues(t, 48, got["report_bps_in"])
}

func TestCollector_Canceled(t *testing.T) {
	c := New()
	c.ReportsDir = "testdata"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func TestCollector_DiagnosticsOmitReportContent(t *testing.T) {
	const marker = "private_report_marker"

	var output bytes.Buffer
	c := newReportsCollector(t, map[string]string{".rtreport": "BPS_IN: 1, " + marker + ", BPS_OUT: " + marker + "\n"})
	c.Logger = logger.NewWithWriter(&output)
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })

	require.NoError(t, c.Check(t.Context()))
	assert.Contains(t, output.String(), "skipped 2 malformed readings")

	writeReport(t, c.ReportsDir, ".rtreport", "BPS_IN: "+marker+"\n")
	err := c.Check(t.Context())
	require.ErrorContains(t, err, "no server statistics")
	collecttest.AssertErrorOmits(t, err, marker)
	assert.NotContains(t, output.String(), marker)
}

// collectTotals runs one collection and returns the totals by flattened metric name.
func collectTotals(c *Collector) (map[string]float64, error) {
	series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	totals := make(map[string]float64, len(series))
	for key, value := range series {
		name, _, _ := strings.Cut(key, "{")
		totals[name] = value
	}
	return totals, err
}

func newReportsCollector(t *testing.T, reports map[string]string) *Collector {
	t.Helper()
	c := New()
	c.ReportsDir = t.TempDir()
	for name, report := range reports {
		writeReport(t, c.ReportsDir, name, report)
	}
	require.NoError(t, c.Init(t.Context()))
	return c
}

func writeReport(t *testing.T, dir, name, report string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(report), 0600))
}
