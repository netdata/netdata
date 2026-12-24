// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"bytes"
	"context"
	"io"
	"math"
	"net"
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
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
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
		prepare    func(*Config)
		wantErr    string
		wantPublic bool
	}{
		"URL and credentials": {
			prepare: func(*Config) {},
		},
		"HTTP/2": {
			prepare: func(cfg *Config) { cfg.ForceHTTP2 = true },
		},
		"no URL": {
			prepare:    func(cfg *Config) { cfg.URL = "" },
			wantErr:    "'url' not set",
			wantPublic: true,
		},
		"URL that cannot be parsed": {
			prepare:    func(cfg *Config) { cfg.URL = "https://jdoe:x9%k4@127.0.0.1" },
			wantErr:    "the URL cannot be parsed",
			wantPublic: true,
		},
		"no username": {
			prepare:    func(cfg *Config) { cfg.Username = "" },
			wantErr:    "'username' and 'password' are required",
			wantPublic: true,
		},
		"no password": {
			prepare:    func(cfg *Config) { cfg.Password = "" },
			wantErr:    "'username' and 'password' are required",
			wantPublic: true,
		},
		"missing CA file": {
			prepare: func(cfg *Config) { cfg.TLSCA = "testdata/missing" },
			wantErr: "init HTTP client",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = "https://127.0.0.1"
			c.Username = "user"
			c.Password = "password"
			test.prepare(&c.Config)
			defer c.Cleanup(t.Context())

			err := c.Init(t.Context())

			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.wantErr)
			for _, secret := range []string{"jdoe", "x9", "k4"} {
				assert.NotContains(t, err.Error(), secret)
			}
			_, public := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		appliance   *fakeAppliance
		wantErr     string
		wantLogouts int32
	}{
		"all components have a state": {
			appliance:   &fakeAppliance{},
			wantLogouts: 1,
		},
		"one component has a state": {
			appliance: &fakeAppliance{
				failHealth: func(component string) bool { return component != "swap" },
			},
			wantLogouts: 1,
		},
		"no component has a state": {
			appliance: &fakeAppliance{
				failHealth: func(string) bool { return true },
			},
			wantErr:     "all health requests failed: GET 'http://",
			wantLogouts: 1,
		},
		"login fails": {
			appliance: &fakeAppliance{
				failSession: true,
			},
			wantErr: "log in: ",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.appliance)

			err := c.Check(t.Context())

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				require.ErrorContains(t, err, "503")
			} else {
				require.NoError(t, err)
			}

			c.Cleanup(t.Context())
			assert.Equal(t, test.wantLogouts, test.appliance.logouts.Load())
		})
	}
}

func TestCollector_CleanupClosesConnections(t *testing.T) {
	var open atomic.Int32
	srv := httptest.NewUnstartedServer(&fakeAppliance{})
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed:
			open.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()
	c := newTestCollectorWithURL(t, srv.URL)
	require.NoError(t, c.Check(t.Context()))
	require.Positive(t, open.Load())

	c.Cleanup(t.Context())

	assert.Eventually(t, func() bool { return open.Load() == 0 }, time.Second, 10*time.Millisecond)
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		appliance   *fakeAppliance
		wantActive  []string
		wantMissing []string
	}{
		"every state": {
			appliance: &fakeAppliance{
				states: map[string]string{
					"system":           "green",
					"applmgmt":         "red",
					"load":             "yellow",
					"mem":              "orange",
					"swap":             "gray",
					"database-storage": "unexpected",
					"storage":          "red",
					// Software updates do not have this state, unlike the other components.
					"software-packages": "yellow",
				},
			},
			wantActive: []string{
				"system_status_green",
				"applmgmt_status_red",
				"load_status_yellow",
				"mem_status_orange",
				"swap_status_gray",
				"database_storage_status_unknown",
				"storage_status_red",
				"software_packages_status_unknown",
			},
		},
		"one request fails": {
			appliance: &fakeAppliance{
				failHealth: func(component string) bool { return component == "software-packages" },
			},
			wantActive: []string{
				"system_status_green",
				"applmgmt_status_green",
				"load_status_green",
				"mem_status_green",
				"swap_status_green",
				"database_storage_status_green",
				"storage_status_green",
			},
			wantMissing: []string{
				"software_packages_status_green",
				"software_packages_status_red",
				"software_packages_status_orange",
				"software_packages_status_gray",
				"software_packages_status_unknown",
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.appliance)

			series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)

			var active, missing []string
			for key, value := range series {
				name, _, _ := strings.Cut(key, "{")
				switch {
				case math.IsNaN(value):
					missing = append(missing, name)
				case value == 1:
					active = append(active, name)
				default:
					assert.Zero(t, value, name)
				}
			}
			assert.ElementsMatch(t, test.wantActive, active)
			assert.ElementsMatch(t, test.wantMissing, missing)
		})
	}
}

func TestCollector_WarnsOncePerFailedComponent(t *testing.T) {
	failed := map[string]bool{"load": true}
	c := newTestCollector(t, &fakeAppliance{
		failHealth: func(component string) bool { return failed[component] },
	})
	var log bytes.Buffer
	c.Logger = logger.NewWithWriter(&log)

	for range 3 {
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
	}
	failed["mem"] = true
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	assert.Equal(t, 1, strings.Count(log.String(), "no health data for 'load'"))
	assert.Equal(t, 1, strings.Count(log.String(), "no health data for 'mem'"))
}

func TestCollector_CollectRecoversFromFailure(t *testing.T) {
	tests := map[string]struct {
		appliance *fakeAppliance
		cancel    bool
		wantErr   string
	}{
		"session check fails": {
			appliance: &fakeAppliance{
				failSession: true,
			},
			wantErr: "check session: ",
		},
		"no component has a state": {
			appliance: &fakeAppliance{
				failHealth: func(string) bool { return true },
			},
			wantErr: "all health requests failed: ",
		},
		"canceled while reading the health": {
			appliance: &fakeAppliance{},
			cancel:    true,
			wantErr:   context.Canceled.Error(),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancel {
				test.appliance.failHealth = func(component string) bool {
					if component == "load" {
						cancel()
					}
					return false
				}
			}
			test.appliance.recovered.Store(true)
			c := newTestCollector(t, test.appliance)
			require.NoError(t, c.Check(t.Context()))

			test.appliance.recovered.Store(false)
			require.ErrorContains(t, c.Collect(ctx), test.wantErr)

			test.appliance.recovered.Store(true)
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// fakeAppliance reports every component as "green", unless states has another one.
type fakeAppliance struct {
	states      map[string]string
	failSession bool // fails the login and the session check
	failHealth  func(component string) bool
	recovered   atomic.Bool // turns the failures off

	logouts atomic.Int32
}

func (a *fakeAppliance) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/rest/com/vmware/cis/session" {
		switch {
		case r.Method == http.MethodDelete:
			a.logouts.Add(1)
		case a.failSession && !a.recovered.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = io.WriteString(w, `{"value":"session"}`)
		}
		return
	}

	component, ok := strings.CutPrefix(r.URL.Path, "/rest/appliance/health/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if a.failHealth != nil && !a.recovered.Load() && a.failHealth(component) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	state := a.states[component]
	if state == "" {
		state = "green"
	}
	_, _ = io.WriteString(w, `{"value":"`+state+`"}`)
}

func newTestCollector(t *testing.T, appliance *fakeAppliance) *Collector {
	t.Helper()
	srv := httptest.NewServer(appliance)
	t.Cleanup(srv.Close)
	return newTestCollectorWithURL(t, srv.URL)
}

func newTestCollectorWithURL(t *testing.T, url string) *Collector {
	t.Helper()
	c := New()
	c.URL = url
	c.Username = "user"
	c.Password = "password"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
