// SPDX-License-Identifier: GPL-3.0-or-later

package nginx

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataStatusMetrics, _        = os.ReadFile("testdata/status.txt")
	dataTengineStatusMetrics, _ = os.ReadFile("testdata/tengine-status.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":           dataConfigJSON,
		"dataConfigYAML":           dataConfigYAML,
		"dataStatusMetrics":        dataStatusMetrics,
		"dataTengineStatusMetrics": dataTengineStatusMetrics,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())

	c.URL = ""
	require.Error(t, c.Init(t.Context()))
}

func TestCollector_ChartTemplate(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		body []byte
		want map[string]float64
	}{
		"nginx": {
			body: dataStatusMetrics,
			want: map[string]float64{
				"active": 1, "reading": 0, "writing": 1, "waiting": 0,
				"accepts": 36, "handled": 36, "requests": 126,
			},
		},
		"tengine": {
			body: dataTengineStatusMetrics,
			want: map[string]float64{
				"active": 1, "reading": 0, "writing": 1, "waiting": 0,
				"accepts": 1140, "handled": 1140, "requests": 1140, "request_time": 75806,
			},
		},
		"distinct counts": {
			body: []byte("Active connections: 42\nserver accepts handled requests\n890 871 1521\n" +
				"Reading: 3 Writing: 14 Waiting: 25\n"),
			want: map[string]float64{
				"active": 42, "reading": 3, "writing": 14, "waiting": 25,
				"accepts": 890, "handled": 871, "requests": 1521,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(test.body)
			})
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			require.NoError(t, collectCycle(t.Context(), c))
			got := make(map[string]float64)
			c.MetricStore().Read().ForEachSeries(func(name string, labels metrix.LabelView, value metrix.SampleValue) {
				assert.Zero(t, labels.Len())
				got[name] = value
			})
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]http.HandlerFunc{
		"not found": http.NotFound,
		"invalid response": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("unexpected response body"))
		},
		"counter overflow": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(bytes.Replace(dataStatusMetrics, []byte("126"), []byte("9223372036854775808"), 1))
		},
		"incomplete HTTP response": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(dataStatusMetrics)+1))
			_, _ = w.Write(dataStatusMetrics)
		},
	}
	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, handler)
			require.Error(t, c.Check(t.Context()))
			err := collectCycle(t.Context(), c)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "unexpected response body")
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Recovery(t *testing.T) {
	responses := make(chan []byte, 3)
	responses <- dataTengineStatusMetrics
	responses <- nil
	responses <- dataStatusMetrics
	close(responses)

	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(<-responses)
	})
	require.NoError(t, collectCycle(t.Context(), c))
	_, ok := c.MetricStore().Read().Value("request_time", nil)
	require.True(t, ok)

	require.Error(t, collectCycle(t.Context(), c))
	assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	require.NoError(t, collectCycle(t.Context(), c))
	reader := c.MetricStore().Read()
	_, ok = reader.Value("request_time", nil)
	assert.False(t, ok)
	requests, ok := reader.Value("requests", nil)
	require.True(t, ok)
	assert.Equal(t, float64(126), requests)
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	c := New()
	c.URL = ts.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	if !ok {
		return errors.New("metric store does not support cycles")
	}
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func TestCollector_LifecycleContextCancelsHTTPRequest(t *testing.T) {
	tests := map[string]func(context.Context, *Collector) error{
		"check": func(ctx context.Context, collector *Collector) error {
			return collector.Check(ctx)
		},
		"collect": collectCycle,
	}
	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			entered := make(chan struct{})
			requestCanceled := make(chan struct{})
			releaseServer := make(chan struct{})
			ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				close(entered)
				select {
				case <-req.Context().Done():
					close(requestCanceled)
				case <-releaseServer:
				}
			}))
			defer ts.Close()
			defer close(releaseServer)

			collector := New()
			collector.URL = ts.URL
			collector.Timeout = confopt.Duration(time.Minute)
			require.NoError(t, collector.Init(context.Background()))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, collector)
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				require.FailNow(t, "test failed", "HTTP request was not received")
			}
			cancel()
			select {
			case <-requestCanceled:
			case <-time.After(time.Second):
				require.FailNow(t, "test failed", "HTTP request ignored lifecycle cancellation")
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				require.FailNow(t, "test failed", "collector ignored lifecycle cancellation")
			}
		})
	}
}

func TestCollector_HidesURLPassword(t *testing.T) {
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })

	tests := map[string]struct {
		url     string
		wantLog string
		wantErr string
	}{
		"endpoint is down": {
			url:     "http://jdoe:x9k4@127.0.0.1:1/stub_status",
			wantLog: "using URL http://jdoe:xxxxx@127.0.0.1:1/stub_status",
			wantErr: "error on HTTP request to 'http://jdoe:xxxxx@127.0.0.1:1/stub_status'",
		},
		"URL cannot be parsed": {
			url:     "http://jdoe:x9%k4@127.0.0.1/stub_status",
			wantLog: "using URL <invalid URL>",
			wantErr: "failed to create HTTP request: the URL cannot be parsed",
		},
		"URL has no scheme": {
			url:     "jdoe:x9k4@127.0.0.1/stub_status",
			wantLog: "using URL <invalid URL>",
			wantErr: "failed to create HTTP request: the URL must start with 'http://' or 'https://'",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			collr := New()
			collr.Logger = logger.NewWithWriter(&logs)
			collr.URL = test.url

			require.NoError(t, collr.Init(t.Context()))
			err := collr.Check(t.Context())

			require.ErrorContains(t, err, test.wantErr)
			assert.Contains(t, logs.String(), test.wantLog)
			for _, part := range []string{"x9", "k4"} {
				assert.NotContains(t, err.Error(), part)
				assert.NotContains(t, logs.String(), part)
			}
		})
	}
}
