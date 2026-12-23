// SPDX-License-Identifier: GPL-3.0-or-later

package squid

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
	dataCounters, _   = os.ReadFile("testdata/counters.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
		"dataCounters":   dataCounters,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), dataConfigJSON, dataConfigYAML)
}

func TestCollector_Artifacts(t *testing.T) {
	c := New()
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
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
		"missing TLS CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			test.prepare(c)
			defer c.Cleanup(t.Context())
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
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/squid-internal-mgr/counters", r.URL.RequestURI())
		_, _ = w.Write(dataCounters)
	})

	require.NoError(t, c.Check(t.Context()))
	assert.Empty(t, c.MetricStore().Read().HostScopes())

	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	got := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(_ string, labels metrix.LabelView, value float64) {
		field, ok := labels.Get(metrix.MeasureSetFieldLabel)
		require.True(t, ok)
		got[field] = value
	})
	assert.Equal(t, map[string]float64{
		"client_http.errors":         5,
		"client_http.hit_kbytes_out": 11,
		"client_http.hits":           1,
		"client_http.kbytes_in":      566,
		"client_http.kbytes_out":     16081,
		"client_http.requests":       9019,
		"server.all.errors":          0,
		"server.all.kbytes_in":       0,
		"server.all.kbytes_out":      0,
		"server.all.requests":        0,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]struct {
		body    string
		status  int
		closed  bool
		wantErr string
	}{
		"empty response":      {wantErr: "no metrics found"},
		"unexpected response": {body: "unrelated text", wantErr: "no metrics found"},
		"unselected counter":  {body: "server.http.requests = 1", wantErr: "no metrics found"},
		"invalid counter":     {body: "client_http.hits = 0.5", wantErr: "no metrics found"},
		"forbidden":           {status: http.StatusForbidden, wantErr: "403"},
		"connection refused":  {closed: true, wantErr: "HTTP request"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var handler http.HandlerFunc
			if !test.closed {
				handler = func(w http.ResponseWriter, _ *http.Request) {
					if test.status != 0 {
						w.WriteHeader(test.status)
					}
					_, _ = w.Write([]byte(test.body))
				}
			}
			c := newTestCollector(t, handler)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Empty(t, c.MetricStore().Read(metrix.ReadRaw()).HostScopes())
		})
	}
}

func TestCollector_PartialCounters(t *testing.T) {
	partial := []byte(`client_http.requests = 3
  client_http.requests = 7
client_http.requests = bad
client_http.hits = 1.5
server.http.errors = 8
client_http.kbytes_in = 0
`)
	responses := make(chan []byte, 1)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		select {
		case body := <-responses:
			_, _ = w.Write(body)
		default:
			t.Error("unexpected request")
		}
	})
	engine := collecttest.NewChartEngine(t, c)
	poll := func(body []byte, first bool) (gaps []string, values []int64) {
		t.Helper()
		responses <- body
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction, chartengine.CreateDimensionAction:
				require.True(t, first, "unexpected late definition: %v", a)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if v.IsEmpty {
						gaps = append(gaps, a.ChartID+"/"+v.Name)
					} else {
						values = append(values, v.Int64)
					}
				}
			default:
				t.Fatalf("unexpected chart change %T", a)
			}
		}
		return gaps, values
	}

	// A partial first poll must define even the entirely absent server charts.
	missing, values := poll(partial, true)
	require.NotEmpty(t, missing)
	assert.ElementsMatch(t, []int64{0, 7}, values)
	gaps, full := poll(dataCounters, false)
	assert.Empty(t, gaps)
	assert.Len(t, full, len(missing)+len(values))

	// Keep gaps past the default expiry, then recover without recreating charts.
	for range 12 {
		gaps, values = poll(partial, false)
		assert.ElementsMatch(t, missing, gaps)
		assert.ElementsMatch(t, []int64{0, 7}, values)
	}
	gaps, values = poll(dataCounters, false)
	assert.Empty(t, gaps)
	assert.ElementsMatch(t, full, values)
}

func TestCollector_TruncatedResponse(t *testing.T) {
	var requests atomic.Int32
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		n := requests.Add(1)
		if n == 2 {
			w.Header().Set("Content-Length", "100")
		}
		_, _ = fmt.Fprintf(w, "client_http.requests = %d\n", n)
	})

	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)
	labels := metrix.Labels{
		metrix.MeasureSetFieldLabel: "client_http.requests",
	}
	v, ok := reader.Value("counters_client_http.requests", labels)
	require.True(t, ok)
	assert.Equal(t, 1.0, v)

	_, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	v, ok = c.MetricStore().Read(metrix.ReadFlatten()).Value("counters_client_http.requests", labels)
	require.True(t, ok)
	assert.Equal(t, 3.0, v)
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := newTestCollector(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request after cancellation")
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func TestCollector_Collect_ProxyCredentials(t *testing.T) {
	const jobCredentials = "Basic am9iOnNlY3JldA==" // job:secret

	tests := map[string]struct {
		viaProxy bool
		password string
		headers  map[string]string
		want     []string
	}{
		"without proxy URL they are sent to Squid": {
			password: "secret",
			want:     []string{jobCredentials},
		},
		"with proxy URL they are sent to the proxy": {
			viaProxy: true,
			password: "secret",
			want:     []string{jobCredentials},
		},
		"a configured header takes precedence": {
			password: "secret",
			headers:  map[string]string{"Proxy-Authorization": "custom"},
			want:     []string{"custom"},
		},
		"without password they are not sent": {},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// A proxy receives the absolute URL of the endpoint.
				assert.Equal(t, test.viaProxy, r.URL.IsAbs())
				assert.Equal(t, test.want, r.Header.Values("Proxy-Authorization"))
				_, _ = w.Write(dataCounters)
			}))
			defer srv.Close()

			collr := New()
			collr.URL = srv.URL
			if test.viaProxy {
				collr.URL = "http://squid.test:3128"
				collr.ProxyURL = srv.URL
			}
			collr.ProxyUsername = "job"
			collr.ProxyPassword = test.password
			collr.Headers = test.headers
			require.NoError(t, collr.Init(t.Context()))
			defer collr.Cleanup(t.Context())

			_, err := collecttest.CollectScalarSeries(collr, metrix.ReadFlatten())
			require.NoError(t, err)
		})
	}
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	if handler == nil {
		srv.Close()
	} else {
		t.Cleanup(srv.Close)
	}
	c := New()
	c.URL = srv.URL
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	return c
}
