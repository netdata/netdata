// SPDX-License-Identifier: GPL-3.0-or-later

package nginxunit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataVer1291Status, _ = os.ReadFile("testdata/v1.29.1/status.json")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":    dataConfigJSON,
		"dataConfigYAML":    dataConfigYAML,
		"dataVer1291Status": dataVer1291Status,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		config  Config
		wantErr bool
	}{
		"default config": {config: New().Config},
		"missing URL":    {wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	var response atomic.Value
	response.Store(dataVer1291Status)
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/control/status", r.URL.Path)
		_, _ = w.Write(response.Load().([]byte))
	})

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"connections_accepted_total": 1,
		"connections_active":         1,
		"connections_closed_total":   1,
		"connections_idle":           1,
		"requests_total":             1,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	response.Store([]byte(`{"requests":{"total":42}}`))
	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	reader := c.MetricStore().Read()
	assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)
	assert.EqualValues(t, 1, reader.CollectMeta().LastSuccessSeq)
	_, ok := reader.Value("requests_total", nil)
	assert.False(t, ok, "a failed poll must not publish the previous request count")

	response.Store([]byte(`{
        "connections":{"accepted":123,"active":7,"idle":5,"closed":111},
        "requests":{"total":891}
    }`))
	got, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"connections_accepted_total": 123,
		"connections_active":         7,
		"connections_closed_total":   111,
		"connections_idle":           5,
		"requests_total":             891,
	}, got)
}

func TestCollector_StatusErrors(t *testing.T) {
	for name, test := range map[string]struct {
		code    int
		body    string
		wantErr string
	}{
		"missing connections": {code: http.StatusOK, body: `{"requests":{"total":1}}`, wantErr: "no connections"},
		"invalid JSON":        {code: http.StatusOK, body: "not JSON", wantErr: "parsing response"},
		"not found":           {code: http.StatusNotFound, wantErr: "404"},
		"Unit error":          {code: http.StatusForbidden, body: `{"error":"Access denied"}`, wantErr: "Access denied"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.code)
				_, _ = w.Write([]byte(test.body))
			})

			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestCollector_ConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())

	assert.Error(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	assert.Error(t, err)
}

func TestCollector_Cancellation(t *testing.T) {
	c := newTestCollector(t, http.NotFound)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL + "/control"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
