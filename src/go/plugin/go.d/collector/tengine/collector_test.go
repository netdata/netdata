// SPDX-License-Identifier: GPL-3.0-or-later

package tengine

import (
	"context"
	_ "embed"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	//go:embed testdata/config.json
	dataConfigJSON []byte
	//go:embed testdata/config.yaml
	dataConfigYAML []byte
	//go:embed testdata/status.txt
	dataStatus string
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr bool
	}{
		"default config": {prepare: func(*Collector) {}},
		"missing URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: true,
		},
		"missing CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			test.prepare(c)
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
	tests := map[string]struct {
		body string
		want map[string]float64
	}{
		"sum all keys": {
			body: dataStatus,
			want: map[string]float64{
				"bytes_in":                 5944,
				"bytes_out":                20483,
				"conn_total":               354,
				"http_200":                 1536,
				"http_206":                 0,
				"http_2xx":                 1536,
				"http_302":                 43,
				"http_304":                 0,
				"http_3xx":                 50,
				"http_403":                 1,
				"http_404":                 75,
				"http_416":                 0,
				"http_499":                 0,
				"http_4xx":                 80,
				"http_500":                 0,
				"http_502":                 1,
				"http_503":                 0,
				"http_504":                 0,
				"http_508":                 0,
				"http_5xx":                 1,
				"http_other_detail_status": 11,
				"http_other_status":        0,
				"http_ups_4xx":             26,
				"http_ups_5xx":             1,
				"req_total":                1672,
				"rt":                       1339,
				"ups_req":                  268,
				"ups_rt":                   644,
				"ups_tries":                268,
			},
		},
		"distinct values in default column order": {
			body: "1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29\n",
			want: map[string]float64{
				"bytes_in":                 1,
				"bytes_out":                2,
				"conn_total":               3,
				"req_total":                4,
				"http_2xx":                 5,
				"http_3xx":                 6,
				"http_4xx":                 7,
				"http_5xx":                 8,
				"http_other_status":        9,
				"rt":                       10,
				"ups_req":                  11,
				"ups_rt":                   12,
				"ups_tries":                13,
				"http_200":                 14,
				"http_206":                 15,
				"http_302":                 16,
				"http_304":                 17,
				"http_403":                 18,
				"http_404":                 19,
				"http_416":                 20,
				"http_499":                 21,
				"http_500":                 22,
				"http_502":                 23,
				"http_503":                 24,
				"http_504":                 25,
				"http_508":                 26,
				"http_other_detail_status": 27,
				"http_ups_4xx":             28,
				"http_ups_5xx":             29,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(test.body))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			reader := c.MetricStore().Read()
			for field := range test.want {
				meta, ok := reader.SeriesMeta(field, nil)
				require.True(t, ok, field)
				assert.Equal(t, metrix.MetricKindCounter, meta.Kind, field)
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectErrors(t *testing.T) {
	tests := map[string]struct {
		handler http.HandlerFunc
		wantErr string
	}{
		"HTTP error": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"empty response": {
			handler: respond(""),
			wantErr: "empty reqstat",
		},
		"not a status page": {
			handler: respond("not reqstat"),
			wantErr: "row 1",
		},
		"too few counters": {
			handler: respond("example.org,1,2,3"),
			wantErr: "row 1",
		},
		"too many counters": {
			handler: respond(strings.TrimSpace(dataStatus) + ",1"),
			wantErr: "row 3",
		},
		"invalid counter": {
			handler: respond(strings.Replace(dataStatus, "1594,2181", "1594,invalid", 1)),
			wantErr: "bytes_out",
		},
		"truncated after a valid row": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "1000")
				_, _ = io.WriteString(w, dataStatus)
			},
			wantErr: "read reqstat",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestCollector_AbortAndRecover(t *testing.T) {
	responses := make(chan string, 3)
	responses <- dataStatus
	responses <- strings.TrimSpace(dataStatus) + "\n1,broken"
	responses <- strings.TrimSpace(dataStatus) + "\n" + dataStatus
	close(responses)

	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, <-responses)
	})
	want, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	store := c.MetricStore()
	success := store.Read().CollectMeta().LastSuccessSeq

	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	assert.Equal(t, success, store.Read().CollectMeta().LastSuccessSeq)
	_, ok := store.Read().Value("bytes_in", nil)
	assert.False(t, ok)

	recovered, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	for name, value := range want {
		want[name] = 2 * value
	}
	assert.Equal(t, want, recovered)
}

func TestCollector_Unreachable(t *testing.T) {
	srv := httptest.NewServer(nil)
	srv.Close()

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())

	assert.Error(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	assert.Error(t, err)
}

func TestCollector_Canceled(t *testing.T) {
	c := newTestCollector(t, respond(dataStatus))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func TestCollector_ChartTemplate(t *testing.T) {
	c := New()
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
}

func respond(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL + "/us"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
