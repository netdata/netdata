// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr string
	}{
		"default config": {},
		"missing URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: "config validation: 'url' not set",
		},
		"URL without scheme": {
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8000" },
			wantErr: "config validation: the URL cannot be parsed",
		},
		"missing TLS CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: "init HTTP client",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		page []byte
		want map[string]float64
	}{
		"one source": {
			page: readFile(t, "testdata/stats_single_source.json"),
			want: map[string]float64{
				`source_listeners{source="abc"}`: 1,
			},
		},
		"several sources": {
			page: readFile(t, "testdata/stats_multi_source.json"),
			want: map[string]float64{
				`source_listeners{source="abc"}`: 1,
				`source_listeners{source="efg"}`: 10,
			},
		},
		// Icecast 2.4.4 sends these names without quotes.
		"names that look like a number or a boolean": {
			page: []byte(`{"icestats":{"source":[
				{"server_name":538,"listeners":4},
				{"server_name":99.50,"listeners":5},
				{"server_name":true,"listeners":6},
				{"server_name":"007","listeners":7}
			]}}`),
			want: map[string]float64{
				`source_listeners{source="538"}`:   4,
				`source_listeners{source="99.50"}`: 5,
				`source_listeners{source="true"}`:  6,
				`source_listeners{source="007"}`:   7,
			},
		},
		"empty name": {
			page: []byte(`{"icestats":{"source":[
				{"server_name":null,"listeners":7},
				{"server_name":"Radio FM","listeners":9}
			]}}`),
			want: map[string]float64{
				`source_listeners{source="Radio FM"}`: 9,
			},
		},
		"source without a name": {
			page: []byte(`{"icestats":{"source":[
				{"listeners":7},
				{"server_name":"Radio FM","listeners":9}
			]}}`),
			want: map[string]float64{
				`source_listeners{source="Radio FM"}`: 9,
			},
		},
		"sources with one name": {
			page: []byte(`{"icestats":{"source":[
				{"server_name":"Radio FM","listeners":9},
				{"server_name":"Radio FM","listeners":0}
			]}}`),
			want: map[string]float64{
				`source_listeners{source="Radio FM"}`: 0,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, test.page)
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			assert.Empty(t, c.sources)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CheckRequiresNamedSource(t *testing.T) {
	c, _ := newTestCollector(t, statusPage(t, sourceStats{Listeners: 4}))
	err := c.Check(t.Context())
	assert.EqualError(t, err, "Icecast reports no source with a name")
	public, _ := dyncfg.PublicMessage(err)
	assert.Equal(t, err.Error(), public)
}

func TestCollector_Errors(t *testing.T) {
	const (
		notIcecast = "the response is not an Icecast status page"
		noSources  = "Icecast reports no sources"
	)

	tests := map[string]struct {
		page       []byte
		wantErr    string
		wantPublic string
	}{
		"no sources": {
			page:       readFile(t, "testdata/stats_no_sources.json"),
			wantErr:    noSources,
			wantPublic: noSources,
		},
		"empty list of sources": {
			page:       []byte(`{"icestats":{"source":[]}}`),
			wantErr:    noSources,
			wantPublic: noSources,
		},
		"unrelated JSON": {
			page:       []byte(`{"other":{}}`),
			wantErr:    notIcecast,
			wantPublic: notIcecast,
		},
		"invalid type of sources": {
			page:    []byte(`{"icestats":{"source":123}}`),
			wantErr: "error on parsing response",
		},
		"invalid listener count": {
			page:    []byte(`{"icestats":{"source":{"server_name":"abc","listeners":"many"}}}`),
			wantErr: "error on parsing response",
		},
		"invalid JSON": {
			page:    []byte("not JSON"),
			wantErr: "error on parsing response",
		},
		"not found": {
			wantErr: "returned HTTP status code: 404",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, test.page)
			err := c.Check(t.Context())
			assert.ErrorContains(t, err, test.wantErr)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)

			_, err = collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CanceledRequest(t *testing.T) {
	c, _ := newTestCollector(t, readFile(t, "testdata/stats_single_source.json"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}

// statusPage returns the status page of an Icecast with the given sources.
func statusPage(t *testing.T, sources ...sourceStats) []byte {
	t.Helper()
	page, err := json.Marshal(map[string]any{"icestats": map[string]any{"source": sources}})
	require.NoError(t, err)
	return page
}

type testIcecast struct {
	page []byte // the server answers 404 without a page
}

func (s *testIcecast) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.page == nil || r.Method != http.MethodGet || r.RequestURI != "/status-json.xsl" {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(s.page)
}

// newTestCollector returns a collector of a server with the status page. Change the page between collections only.
func newTestCollector(t *testing.T, page []byte) (*Collector, *testIcecast) {
	t.Helper()
	icecast := &testIcecast{page: page}
	srv := httptest.NewServer(icecast)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, icecast
}
