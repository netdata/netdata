// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/credentialfile/testutil"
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
	tests := map[string]struct {
		configure func(*Config)
		wantErr   bool
	}{
		"defaults with a URL": {
			configure: func(*Config) {},
		},
		"URL not set": {
			configure: func(cfg *Config) { cfg.URL = "" },
			wantErr:   true,
		},
		"invalid response pattern": {
			configure: func(cfg *Config) { cfg.ResponseMatch = "(?:ready))" },
			wantErr:   true,
		},
		"invalid header value pattern": {
			configure: func(cfg *Config) {
				cfg.HeaderMatch = []headerMatchConfig{{Key: "Server", Value: "~ (?:nginx))"}}
			},
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = "http://127.0.0.1:38001"
			test.configure(&c.Config)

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
	assert.NotPanics(t, func() { c.Cleanup(context.Background()) })

	c.URL = "http://127.0.0.1:38001"
	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() { c.Cleanup(context.Background()) })
	assert.NotPanics(t, func() { c.Cleanup(context.Background()) })
}

func TestCollector_CheckSendsNoRequest(t *testing.T) {
	var requests atomic.Int64
	c := newTestCollector(t, func(http.ResponseWriter, *http.Request) { requests.Add(1) })
	require.NoError(t, c.Init(t.Context()))

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, requests.Load())

	require.NoError(t, c.Test(t.Context()))
	assert.EqualValues(t, 1, requests.Load())

	// A configuration test is not a sample of the running job.
	require.NoError(t, collectCycle(t, t.Context(), c))
	assert.EqualValues(t, 2, requests.Load())
	assert.Equal(t, sample{
		status:        statusSuccess,
		stateDuration: 5,
	}, readSample(t, c))
}

func TestCollector_InvalidRequest(t *testing.T) {
	const secret = "private-query-sentinel"
	tests := map[string]func(*Config){
		"URL":    func(cfg *Config) { cfg.URL = "http://example.test/%zz?token=" + secret },
		"method": func(cfg *Config) { cfg.Method = "invalid method" },
	}

	for name, configure := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = "http://example.test/?token=" + secret
			configure(&c.Config)
			require.NoError(t, c.Init(t.Context()))

			for _, err := range []error{
				c.Check(t.Context()),
				c.Test(t.Context()),
				collectCycle(t, t.Context(), c),
			} {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), secret)
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	respond := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Server", "nginx")
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}
	}
	redirect := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/target" {
				_, _ = w.Write([]byte("target"))
				return
			}
			w.Header().Set("Location", "/target")
			w.WriteHeader(http.StatusMovedPermanently)
			_, _ = w.Write([]byte(body))
		}
	}
	headerRule := func(rule headerMatchConfig) func(*Config) {
		return func(cfg *Config) { cfg.HeaderMatch = []headerMatchConfig{rule} }
	}

	tests := map[string]struct {
		handler    http.HandlerFunc // nil when nothing listens
		configure  func(*Config)
		wantStatus string
		wantLength int
	}{
		"accepted status": {
			handler:    respond(200, "ready"),
			wantStatus: statusSuccess,
			wantLength: 5,
		},
		"second accepted status": {
			handler:    respond(204, ""),
			configure:  func(cfg *Config) { cfg.AcceptedStatuses = []int{200, 204} },
			wantStatus: statusSuccess,
		},
		"unexpected status": {
			handler:    respond(502, "bad gateway"),
			wantStatus: statusBadStatus,
		},
		"nothing listens": {
			wantStatus: statusNoConnection,
		},
		"no response in time": {
			handler:    func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			configure:  func(cfg *Config) { cfg.Timeout = confopt.Duration(100 * time.Millisecond) },
			wantStatus: statusTimeout,
		},

		"redirect followed": {
			handler:    redirect("moved"),
			wantStatus: statusSuccess,
			wantLength: 6,
		},
		"redirect refused": {
			handler:    redirect("moved"),
			configure:  func(cfg *Config) { cfg.NotFollowRedirect = true },
			wantStatus: statusRedirect,
		},
		"redirect expected": {
			handler: redirect("moved"),
			configure: func(cfg *Config) {
				cfg.NotFollowRedirect = true
				cfg.AcceptedStatuses = []int{301}
				cfg.HeaderMatch = []headerMatchConfig{{Key: "Location", Value: "= /target"}}
			},
			wantStatus: statusSuccess,
		},
		"redirect expected over HTTP/2": {
			handler: redirect(strings.Repeat("moved ", 1000)),
			configure: func(cfg *Config) {
				cfg.NotFollowRedirect = true
				cfg.AcceptedStatuses = []int{301}
				cfg.ForceHTTP2 = true
			},
			wantStatus: statusSuccess,
		},
		"redirect expected, its body is never matched": {
			handler: redirect("moved"),
			configure: func(cfg *Config) {
				cfg.NotFollowRedirect = true
				cfg.AcceptedStatuses = []int{301}
				cfg.ResponseMatch = "moved"
			},
			wantStatus: statusBadContent,
		},

		"body matches": {
			handler:    respond(200, "ready"),
			configure:  func(cfg *Config) { cfg.ResponseMatch = "^read" },
			wantStatus: statusSuccess,
			wantLength: 5,
		},
		"body does not match": {
			handler:    respond(200, "starting"),
			configure:  func(cfg *Config) { cfg.ResponseMatch = "^read" },
			wantStatus: statusBadContent,
			wantLength: 8,
		},
		"body over the size limit": {
			handler:    respond(200, "ready"),
			configure:  func(cfg *Config) { cfg.ResponseBodyLimit = 4 },
			wantStatus: statusBadContent,
		},
		"body cut short": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "10")
				_, _ = w.Write([]byte("ready"))
			},
			wantStatus: statusBadContent,
		},

		"required header present": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Key: "Server",
			}),
			wantStatus: statusSuccess,
			wantLength: 5,
		},
		"required header absent": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Key: "X-Cache",
			}),
			wantStatus: statusBadHeader,
			wantLength: 5,
		},
		"required header value matches": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Key:   "Server",
				Value: "= nginx",
			}),
			wantStatus: statusSuccess,
			wantLength: 5,
		},
		"required header value differs": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Key:   "Server",
				Value: "= apache",
			}),
			wantStatus: statusBadHeader,
			wantLength: 5,
		},
		"excluded header absent": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Exclude: true,
				Key:     "X-Cache",
			}),
			wantStatus: statusSuccess,
			wantLength: 5,
		},
		"excluded header present": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Exclude: true,
				Key:     "Server",
			}),
			wantStatus: statusBadHeader,
			wantLength: 5,
		},
		"excluded header value differs": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Exclude: true,
				Key:     "Server",
				Value:   "= apache",
			}),
			wantStatus: statusSuccess,
			wantLength: 5,
		},
		"excluded header value matches": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Exclude: true,
				Key:     "Server",
				Value:   "= nginx",
			}),
			wantStatus: statusBadHeader,
			wantLength: 5,
		},

		"every header rule counts": {
			handler: respond(200, "ready"),
			configure: func(cfg *Config) {
				cfg.HeaderMatch = []headerMatchConfig{{Key: "Server"}, {Key: "X-Cache"}}
			},
			wantStatus: statusBadHeader,
			wantLength: 5,
		},
		"empty header value counts as absent": {
			handler: func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("X-Cache", "") },
			configure: headerRule(headerMatchConfig{
				Key: "X-Cache",
			}),
			wantStatus: statusBadHeader,
		},
		"header rule without a key is ignored": {
			handler: respond(200, "ready"),
			configure: headerRule(headerMatchConfig{
				Value: "= nginx",
			}),
			wantStatus: statusSuccess,
			wantLength: 5,
		},

		"cookie file": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				if _, err := r.Cookie("JSESSIONID"); err != nil {
					w.WriteHeader(http.StatusUnauthorized)
				}
			},
			configure:  func(cfg *Config) { cfg.CookieFile = "testdata/cookie.txt" },
			wantStatus: statusSuccess,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)
			if test.configure != nil {
				test.configure(&c.Config)
			}
			files := testutil.New()
			c.statCookieFile = files.Stat
			c.openCookieFile = files.Open
			require.NoError(t, c.Init(t.Context()))

			// A failed check is a result, not a collection error.
			require.NoError(t, c.Test(t.Context()))
			require.NoError(t, collectCycle(t, t.Context(), c))

			assert.Equal(t, sample{
				status:         test.wantStatus,
				responseLength: float64(test.wantLength),
				stateDuration:  5,
			}, readSample(t, c))
			switch test.wantStatus {
			case statusNoConnection, statusTimeout, statusRedirect:
				assert.Zero(t, readValue(t, c, "response_time"))
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// A debug run shows why a request failed. The URL can hold credentials, so it stays out of the log.
func TestCollector_LogsRequestFailureWithoutURL(t *testing.T) {
	const secret = "private-query-sentinel"
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })

	c := newTestCollector(t, nil)
	var logs bytes.Buffer
	c.Logger = logger.NewWithWriter(&logs)
	c.URL += "/?token=" + secret
	require.NoError(t, c.Init(t.Context()))

	require.NoError(t, collectCycle(t, t.Context(), c))

	assert.Contains(t, logs.String(), "HTTP request failed: dial tcp")
	assert.NotContains(t, logs.String(), secret)
}

func TestCollector_ResponseTimeEndsAtHeaders(t *testing.T) {
	const headersDelay, bodyDelay = 20 * time.Millisecond, 300 * time.Millisecond
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(headersDelay)
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		time.Sleep(bodyDelay)
	})
	require.NoError(t, c.Init(t.Context()))

	start := time.Now()
	require.NoError(t, collectCycle(t, t.Context(), c))
	elapsed := time.Since(start)

	got := readValue(t, c, "response_time")
	assert.GreaterOrEqual(t, got, float64(headersDelay.Milliseconds()))
	assert.Less(t, got, float64((elapsed - bodyDelay/2).Milliseconds()))
}

func TestCollector_ReusesConnection(t *testing.T) {
	remotes := make(map[string]bool)
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		remotes[r.RemoteAddr] = true
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("the body of a rejected status is not checked"))
	})
	require.NoError(t, c.Init(t.Context()))

	for range 3 {
		require.NoError(t, collectCycle(t, t.Context(), c))
	}

	assert.Len(t, remotes, 1)
}

func TestCollector_StateDuration(t *testing.T) {
	codes := []int{200, 502, 503, 200}
	var requests atomic.Int64
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(codes[requests.Add(1)-1])
	})
	require.NoError(t, c.Init(t.Context()))

	var got []sample
	for range codes {
		require.NoError(t, collectCycle(t, t.Context(), c))
		got = append(got, readSample(t, c))
	}

	assert.Equal(t, []sample{
		{status: statusSuccess, stateDuration: 5},
		{status: statusBadStatus, stateDuration: 5},
		{status: statusBadStatus, stateDuration: 10},
		{status: statusSuccess, stateDuration: 5},
	}, got)
}

func TestCollector_FailedCyclePublishesNothing(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	tests := map[string]struct {
		ctx     context.Context
		statErr error
		wantErr error
	}{
		"cookie file unreadable": {
			ctx:     t.Context(),
			statErr: os.ErrNotExist,
			wantErr: os.ErrNotExist,
		},
		"context canceled": {
			ctx:     canceled,
			wantErr: context.Canceled,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(http.ResponseWriter, *http.Request) {})
			files := &cookieFile{
				modTime: time.Unix(1, 0),
			}
			c.CookieFile = "cookies"
			c.statCookieFile = files.Stat
			c.openCookieFile = files.Open
			require.NoError(t, c.Init(t.Context()))
			require.NoError(t, collectCycle(t, t.Context(), c))

			files.statErr = test.statErr
			require.ErrorIs(t, collectCycle(t, test.ctx, c), test.wantErr)
			_, ok := c.MetricStore().Read().StateSet("status", metrix.Labels{
				"url": c.URL,
			})
			assert.False(t, ok)

			// The failed cycle does not count toward the state duration.
			files.statErr = nil
			require.NoError(t, collectCycle(t, t.Context(), c))
			assert.EqualValues(t, 10, readSample(t, c).stateDuration)
		})
	}
}

// newTestCollector returns a collector for a local server. With a nil handler nothing listens.
func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	if handler == nil {
		srv.Close()
	}
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	c.UpdateEvery = 5
	c.Timeout = confopt.Duration(10 * time.Second)
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func collectCycle(t *testing.T, ctx context.Context, c *Collector) error {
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

// sample holds the values that a check determines. The response time varies between runs.
type sample struct {
	status         string
	responseLength float64
	stateDuration  float64
}

func readSample(t *testing.T, c *Collector) sample {
	t.Helper()
	status, ok := c.MetricStore().Read().StateSet("status", metrix.Labels{
		"url": c.URL,
	})
	require.True(t, ok)
	var active []string
	for state, on := range status.States {
		if on {
			active = append(active, state)
		}
	}
	require.Len(t, active, 1)

	return sample{
		status:         active[0],
		responseLength: readValue(t, c, "response_length"),
		stateDuration:  readValue(t, c, "in_state"),
	}
}

func readValue(t *testing.T, c *Collector, name string) float64 {
	t.Helper()
	value, ok := c.MetricStore().Read().Value(name, metrix.Labels{
		"url": c.URL,
	})
	require.True(t, ok, name)
	return value
}
