// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/credentialfile/testutil"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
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
	tests := map[string]struct {
		wantFail bool
		config   Config
	}{
		"success if url set": {
			wantFail: false,
			config: Config{
				HTTPConfig: web.HTTPConfig{
					RequestConfig: web.RequestConfig{
						URL: "http://127.0.0.1:38001",
					},
				},
			},
		},
		"fail with default": {
			wantFail: true,
			config:   New().Config,
		},
		"fail when URL not set": {
			wantFail: true,
			config: Config{
				HTTPConfig: web.HTTPConfig{
					RequestConfig: web.RequestConfig{
						URL: "",
					},
				},
			},
		},
		"fail if wrong response regex": {
			wantFail: true,
			config: Config{
				HTTPConfig: web.HTTPConfig{
					RequestConfig: web.RequestConfig{
						URL: "http://127.0.0.1:38001",
					},
				},
				ResponseMatch: "(?:qwe))",
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config

			if test.wantFail {
				assert.Error(t, collr.Init(context.Background()))
			} else {
				assert.NoError(t, collr.Init(context.Background()))
			}
		})
	}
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
	alerts, err := os.ReadFile("../../../../../health/health.d/httpcheck.conf")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, alerts, template)
	// The alerts derive percentages and up/down from boolean samples, so their units differ.
}

func TestCollector_Cleanup(t *testing.T) {
	collr := New()
	assert.NotPanics(t, func() { collr.Cleanup(context.Background()) })

	collr.URL = "http://127.0.0.1:38001"
	require.NoError(t, collr.Init(context.Background()))
	assert.NotPanics(t, func() { collr.Cleanup(context.Background()) })
}

func TestCollector_CheckDefersHTTPRequest(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	c := New()
	c.URL = srv.URL
	c.UpdateEvery = 5
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, c.Check(ctx))
	require.Zero(t, requests.Load())

	require.NoError(t, runCycle(t, ctx, c))
	assert.EqualValues(t, 1, requests.Load())
	assertObservation(t, c, "success", 0, 5)

	require.NoError(t, c.Test(ctx))
	assert.EqualValues(t, 2, requests.Load())

	require.NoError(t, runCycle(t, ctx, c))
	assertObservation(t, c, "success", 0, 10)
	assert.EqualValues(t, 3, requests.Load())

	c.Method = "invalid method"
	assert.Error(t, c.Check(ctx))
	assert.Error(t, c.Test(ctx))
	assert.EqualValues(t, 3, requests.Load())
}

func TestCollector_InvalidURL(t *testing.T) {
	ctx := context.Background()
	c := New()
	c.URL = "http://example.test/%zz?marker=private-query-sentinel"
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })

	for _, err := range []error{c.Check(ctx), c.Test(ctx), runCycle(t, ctx, c)} {
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "private-query-sentinel")
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		prepare    func() (*Collector, func())
		header     *headerMatchConfig
		bodyLimit  confopt.ByteSize
		wantStatus string
		wantLength int
	}{
		"success": {
			prepare:    prepareSuccessCase,
			wantStatus: "success",
			wantLength: 5,
		},
		"timeout": {
			prepare:    prepareTimeoutCase,
			wantStatus: "timeout",
		},
		"accepted redirect": {
			prepare:    prepareRedirectSuccessCase,
			wantStatus: "success",
		},
		"blocked redirect": {
			prepare:    prepareRedirectFailCase,
			wantStatus: "redirect",
		},
		"bad status": {
			prepare:    prepareBadStatusCase,
			wantStatus: "bad_status",
		},
		"response mismatch": {
			prepare:    prepareBadContentCase,
			wantStatus: "bad_content",
			wantLength: 17,
		},
		"body exceeds limit": {
			prepare:    prepareSuccessCase,
			bodyLimit:  4,
			wantStatus: "bad_content",
		},
		"no connection": {
			prepare:    prepareNoConnectionCase,
			wantStatus: "no_connection",
		},
		"required header present": {
			prepare: prepareSuccessCase,
			header: &headerMatchConfig{
				Key: "header-key2",
			},
			wantStatus: "success",
			wantLength: 5,
		},
		"required value matches": {
			prepare: prepareSuccessCase,
			header: &headerMatchConfig{
				Key:   "header-key2",
				Value: "= header-value",
			},
			wantStatus: "success",
			wantLength: 5,
		},
		"required header absent": {
			prepare: prepareSuccessCase,
			header: &headerMatchConfig{
				Key: "header-key99",
			},
			wantStatus: "bad_header",
			wantLength: 5,
		},
		"required value differs": {
			prepare: prepareSuccessCase,
			header: &headerMatchConfig{
				Key:   "header-key2",
				Value: "= header-value99",
			},
			wantStatus: "bad_header",
			wantLength: 5,
		},
		"excluded header absent": {
			prepare: prepareSuccessCase,
			header: &headerMatchConfig{
				Exclude: true,
				Key:     "header-key99",
			},
			wantStatus: "success",
			wantLength: 5,
		},
		"excluded value differs": {
			prepare: prepareSuccessCase,
			header: &headerMatchConfig{
				Exclude: true,
				Key:     "header-key2",
				Value:   "= header-value99",
			},
			wantStatus: "success",
			wantLength: 5,
		},
		"excluded header present": {
			prepare: prepareSuccessCase,
			header: &headerMatchConfig{
				Exclude: true,
				Key:     "header-key2",
			},
			wantStatus: "bad_header",
			wantLength: 5,
		},
		"excluded value matches": {
			prepare: prepareSuccessCase,
			header: &headerMatchConfig{
				Exclude: true,
				Key:     "header-key2",
				Value:   "= header-value",
			},
			wantStatus: "bad_header",
			wantLength: 5,
		},
		"cookie auth": {
			prepare:    prepareCookieAuthCase,
			wantStatus: "success",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			c, cleanup := test.prepare()
			t.Cleanup(cleanup)
			files := testutil.New()
			c.statCookieFile = files.Stat
			c.openCookieFile = files.Open
			if test.header != nil {
				c.HeaderMatch = []headerMatchConfig{*test.header}
			}
			c.ResponseBodyLimit = test.bodyLimit
			require.NoError(t, c.Init(ctx))
			t.Cleanup(func() { c.Cleanup(ctx) })

			// Endpoint failures are measured outcomes, including during a DynCfg test.
			require.NoError(t, c.Test(ctx))
			for cycle := 1; cycle <= 2; cycle++ {
				require.NoError(t, runCycle(t, ctx, c))
				assertObservation(t, c, test.wantStatus, test.wantLength, cycle*c.UpdateEvery)
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_StateTransitions(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch requests.Add(1) {
		case 2, 3:
			w.WriteHeader(http.StatusBadGateway)
		default:
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = w.Write([]byte("ready"))
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	c := New()
	c.URL = srv.URL
	c.UpdateEvery = 5
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })

	require.NoError(t, runCycle(t, ctx, c))
	assertObservation(t, c, "success", 5, 5)
	elapsed, ok := c.MetricStore().Read().Value("response_time", metrix.Labels{
		"url": c.URL,
	})
	require.True(t, ok)
	assert.GreaterOrEqual(t, elapsed, 10.0)

	require.NoError(t, runCycle(t, ctx, c))
	assertObservation(t, c, "bad_status", 0, 5)
	require.NoError(t, runCycle(t, ctx, c))
	assertObservation(t, c, "bad_status", 0, 10)
	require.NoError(t, runCycle(t, ctx, c))
	assertObservation(t, c, "success", 5, 5)
}

func TestCollector_AbortedCycle(t *testing.T) {
	ctx := context.Background()
	c, cleanup := prepareSuccessCase()
	t.Cleanup(cleanup)
	files := &cookieReader{
		modTime: time.Unix(1, 0),
	}
	c.CookieFile = "cookies"
	c.statCookieFile = files.Stat
	c.openCookieFile = files.Open
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, runCycle(t, ctx, c))
	assertObservation(t, c, "success", 5, 1)

	files.statErr = os.ErrNotExist
	require.Error(t, c.Check(ctx))
	require.Error(t, c.Test(ctx))
	require.Error(t, runCycle(t, ctx, c))
	files.statErr = nil

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, runCycle(t, canceled, c), context.Canceled)
	meta := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
	assert.EqualValues(t, 1, meta.LastSuccessSeq)
	_, fresh := c.MetricStore().Read().StateSet("status", metrix.Labels{
		"url": c.URL,
	})
	assert.False(t, fresh)
	assertObservation(t, c, "success", 5, 1, metrix.ReadRaw())

	require.NoError(t, runCycle(t, ctx, c))
	assertObservation(t, c, "success", 5, 2)
}

func runCycle(t *testing.T, ctx context.Context, c *Collector) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func assertObservation(
	t *testing.T,
	c *Collector,
	wantStatus string,
	wantLength, wantDuration int,
	opts ...metrix.ReadOption,
) {
	t.Helper()
	reader := c.MetricStore().Read(opts...)
	labels := metrix.Labels{
		"url": c.URL,
	}
	status, ok := reader.StateSet("status", labels)
	require.True(t, ok)
	assert.True(t, status.States[wantStatus], "expected active state %q, got %v", wantStatus, status.States)
	for state, active := range status.States {
		assert.Equal(t, state == wantStatus, active, state)
	}
	length, ok := reader.Value("response_length", labels)
	require.True(t, ok)
	assert.EqualValues(t, wantLength, length)
	duration, ok := reader.Value("in_state", labels)
	require.True(t, ok)
	assert.EqualValues(t, wantDuration, duration)
	elapsed, ok := reader.Value("response_time", labels)
	require.True(t, ok)
	switch wantStatus {
	case "no_connection", "timeout", "redirect":
		assert.Zero(t, elapsed)
	default:
		assert.GreaterOrEqual(t, elapsed, 0.0)
	}
}

func prepareSuccessCase() (*Collector, func()) {
	collr := New()
	collr.UpdateEvery = 1
	collr.ResponseMatch = "match"

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("header-key1", "header-value")
			w.Header().Set("header-key2", "header-value")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("match"))
		}))

	collr.URL = srv.URL

	return collr, srv.Close
}

func prepareTimeoutCase() (*Collector, func()) {
	collr := New()
	collr.UpdateEvery = 1
	collr.Timeout = confopt.Duration(time.Millisecond * 100)

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(collr.Timeout.Duration() + time.Millisecond*100)
		}))

	collr.URL = srv.URL

	return collr, srv.Close
}

func prepareRedirectSuccessCase() (*Collector, func()) {
	collr := New()
	collr.UpdateEvery = 1
	collr.NotFollowRedirect = true
	collr.AcceptedStatuses = []int{301}

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com", http.StatusMovedPermanently)
		}))

	collr.URL = srv.URL

	return collr, srv.Close
}

func prepareRedirectFailCase() (*Collector, func()) {
	collr := New()
	collr.UpdateEvery = 1
	collr.NotFollowRedirect = true

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com", http.StatusMovedPermanently)
		}))

	collr.URL = srv.URL

	return collr, srv.Close
}

func prepareBadStatusCase() (*Collector, func()) {
	collr := New()
	collr.UpdateEvery = 1

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))

	collr.URL = srv.URL

	return collr, srv.Close
}

func prepareBadContentCase() (*Collector, func()) {
	collr := New()
	collr.UpdateEvery = 1
	collr.ResponseMatch = "no match"

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("hello and goodbye"))
		}))

	collr.URL = srv.URL

	return collr, srv.Close
}

func prepareNoConnectionCase() (*Collector, func()) {
	collr := New()
	collr.UpdateEvery = 1
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	collr.URL = srv.URL
	return collr, func() {}
}

func prepareCookieAuthCase() (*Collector, func()) {
	collr := New()
	collr.UpdateEvery = 1
	collr.CookieFile = "testdata/cookie.txt"

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if _, err := r.Cookie("JSESSIONID"); err != nil {
				w.WriteHeader(http.StatusUnauthorized)
			} else {
				w.WriteHeader(http.StatusOK)
			}
		}))

	collr.URL = srv.URL

	return collr, srv.Close
}
