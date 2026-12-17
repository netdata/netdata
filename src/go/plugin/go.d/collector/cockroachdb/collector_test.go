// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// marker makes a scrape pass as one of a CockroachDB node.
const marker = markerMetric + " 0\n"

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(),
		readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		change   func(*Config)
		wantFail bool
	}{
		"default config": {
			change: func(*Config) {},
		},
		"URL is not set": {
			change:   func(cfg *Config) { cfg.URL = "" },
			wantFail: true,
		},
		"CA file does not exist": {
			change:   func(cfg *Config) { cfg.TLSCA = "testdata/missing.pem" },
			wantFail: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			test.change(&c.Config)

			err := c.Init(t.Context())

			if test.wantFail {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })

	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() {
		c.Cleanup(t.Context())
		c.Cleanup(t.Context())
	})
}

func TestCollector_Check(t *testing.T) {
	c, _ := newTestCollector(t, marker+"sys_uptime 100\n")

	require.NoError(t, c.Check(t.Context()))

	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq, "Check must not publish metrics")
}

func TestCollector_Collect(t *testing.T) {
	c, _ := newTestCollector(t, string(readFile(t, "testdata/metrics.txt")))

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	// Read as reported, with decimals kept, and calculated.
	for name, want := range map[string]float64{
		"sys_fd_open":                         47,
		"sys_host_net_recv_bytes":             234392325,
		"sys_cpu_combined_percent_normalized": 852,
		"rebalancing_writespersecond":         213024,
		"capacity_usable":                     40402194045500,
		"capacity_unusable":                   23800157791684,
		"capacity_used_percent":               37071,
		"capacity_usable_used_percent":        0,
		"rocksdb_block_cache_hit_rate":        92104,
		"replicas_active":                     0,
	} {
		if assert.Contains(t, got, name) {
			assert.Equal(t, want, got[name], name)
		}
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_FailedScrapeIsNotPublished(t *testing.T) {
	tests := map[string]struct {
		change    func(*testNode)
		wantError string
	}{
		"not CockroachDB": {
			change:    func(n *testNode) { n.metrics = string(readFile(t, "testdata/non_cockroachdb.txt")) },
			wantError: "returned metrics aren't CockroachDB metrics",
		},
		"no metric to chart": {
			change:    func(n *testNode) { n.metrics = marker },
			wantError: "no metrics collected",
		},
		"not a metrics page": {
			change:    func(n *testNode) { n.metrics = "hello and\n goodbye" },
			wantError: "scrape CockroachDB metrics",
		},
		"HTTP error": {
			change:    func(n *testNode) { n.status = http.StatusNotFound },
			wantError: "404",
		},
		"connection refused": {
			change:    func(n *testNode) { n.server.Close() },
			wantError: "connection refused",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, node := newTestCollector(t, "")
			test.change(node)

			require.ErrorContains(t, c.Check(t.Context()), test.wantError)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantError)

			assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
		})
	}
}

func TestCollector_CanceledScrapeFails(t *testing.T) {
	c, _ := newTestCollector(t, marker+"sys_uptime 100\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

// testNode is the HTTP endpoint of a node. Tests can change what it returns between scrapes.
type testNode struct {
	server  *httptest.Server
	status  int
	metrics string
}

func newTestCollector(t *testing.T, metrics string) (*Collector, *testNode) {
	t.Helper()
	node := &testNode{
		status:  http.StatusOK,
		metrics: metrics,
	}
	node.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(node.status)
		_, _ = w.Write([]byte(node.metrics))
	}))
	t.Cleanup(node.server.Close)

	c := New()
	c.UpdateEvery = metricsSampleInterval
	c.URL = node.server.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, node
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}
