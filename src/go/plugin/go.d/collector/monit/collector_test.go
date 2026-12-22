// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, &Collector{}, json, yaml)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form enables retries by default. File jobs must opt in.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["monit"], New().Config, "autodetection_retry")
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		configure func(*Collector)
		wantErr   bool
	}{
		"default": {},
		"missing URL": {
			configure: func(c *Collector) { c.URL = "" },
			wantErr:   true,
		},
		"missing CA certificate": {
			configure: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr:   true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Cleanup(t.Context())
			if test.configure != nil {
				test.configure(c)
			}
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	data, err := os.ReadFile("testdata/v5.33.0/status.xml")
	require.NoError(t, err)
	c := newTestCollector(t, string(data), string(data))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	charts := newServiceCharts(t, c)
	assert.Equal(t, map[string]string{
		"directory/directoryAlert":       "error",
		"directory/directoryDisabled":    "not_monitored",
		"directory/directoryNotExists":   "error",
		"directory/directoryOk":          "ok",
		"file/fileAlert":                 "error",
		"file/fileDisabled":              "not_monitored",
		"file/fileNotExists":             "error",
		"file/fileOk":                    "ok",
		"filesystem/filesystemAlert":     "error",
		"filesystem/filesystemDisabled":  "not_monitored",
		"filesystem/filesystemNotExists": "error",
		"filesystem/filsystemOk":         "ok",
		"host/hostAlert":                 "error",
		"host/hostDisabled":              "not_monitored",
		"host/hostNotExists":             "error",
		"host/hostOk":                    "ok",
		"network/networkAlert":           "error",
		"network/networkDisabled":        "not_monitored",
		"network/networkNotExists":       "error",
		"network/networkOk":              "ok",
		"process/processAlert":           "error",
		"process/processDisabled":        "not_monitored",
		"process/processNotExists":       "error",
		"process/processOk":              "ok",
		"system/pve-deb-work":            "ok",
	}, charts.collect(t, "pve-deb-work"))
	uptime, ok := c.MetricStore().Read().Value("uptime", nil)
	require.True(t, ok)
	assert.Equal(t, float64(33), uptime)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, test := range map[string]struct {
		body    string
		refused bool
		cancel  bool
	}{
		"missing server":     {body: "<response/>"},
		"invalid XML":        {body: "invalid"},
		"partial response":   {body: "<monit><server><uptime>33</uptime></server><service>"},
		"HTTP 404":           {},
		"connection refused": {refused: true},
		"canceled":           {cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.body, test.body)
			if test.refused {
				srv := httptest.NewServer(http.NotFoundHandler())
				srv.Close()
				c.URL = srv.URL
			}
			ctx := t.Context()
			if test.cancel {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			require.Error(t, c.Check(ctx))
			err := collectFailure(t, c, ctx)
			if test.cancel {
				assert.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

func collectFailure(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	before := store.Read().CollectMeta()
	cycle := store.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	require.Error(t, err)
	after := store.Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
	assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
	return err
}

// Each request consumes one full status response. Empty responses simulate a missing endpoint.
func newTestCollector(t *testing.T, responses ...string) *Collector {
	t.Helper()
	replies := make(chan string, len(responses))
	for _, body := range responses {
		replies <- body
	}
	close(replies)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/monit/_status?format=xml&level=full", r.RequestURI)
		body, ok := <-replies
		assert.True(t, ok, "unexpected status request")
		if body == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL + "/monit"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
