// SPDX-License-Identifier: GPL-3.0-or-later

package client

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

func TestClient_Session(t *testing.T) {
	gateway := &fakeGateway{}
	c := newTestClient(t, gateway, web.RequestConfig{})
	assert.False(t, c.LoggedIn())

	require.NoError(t, c.Login(t.Context()))
	assert.True(t, c.LoggedIn())

	instances, err := c.Instances(t.Context())
	require.NoError(t, err)
	assert.Equal(t, &Instances{
		StoragePools: []StoragePool{{ID: "pool1"}},
	}, instances)

	stats, err := c.SelectedStatistics(t.Context())
	require.NoError(t, err)
	assert.Equal(t, &SelectedStatistics{
		SDCs: map[string]SDCStatistics{"sdc1": {NumOfMappedVolumes: 2}},
	}, stats)

	require.NoError(t, c.Logout(t.Context()))
	assert.False(t, c.LoggedIn())
	assert.Equal(t, []string{
		"GET /base/api/login",
		"GET /base/api/instances",
		"POST /base/api/instances/querySelectedStatistics",
		"GET /base/api/logout",
	}, gateway.requests)
}

func TestClient_RenewsRejectedToken(t *testing.T) {
	gateway := &fakeGateway{}
	c := newTestClient(t, gateway, web.RequestConfig{})
	require.NoError(t, c.Login(t.Context()))

	for range 3 {
		gateway.token = ""
		_, err := c.Instances(t.Context())
		require.NoError(t, err)
	}

	assert.EqualValues(t, 1, gateway.connections.Load(), "a rejected request must not hold its connection")
}

func TestClient_LogsInAfterFailedRenewal(t *testing.T) {
	gateway := &fakeGateway{}
	c := newTestClient(t, gateway, web.RequestConfig{})
	require.NoError(t, c.Login(t.Context()))

	gateway.token = ""
	gateway.loginStatus = http.StatusServiceUnavailable
	_, err := c.Instances(t.Context())
	require.ErrorContains(t, err, "log in: ")

	gateway.loginStatus = 0
	gateway.requests = nil
	_, err = c.Instances(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{
		"GET /base/api/login",
		"GET /base/api/instances",
	}, gateway.requests)
}

func TestClient_RequestConfig(t *testing.T) {
	gateway := &fakeGateway{
		requiredHeader: "X-Proxy-Token",
	}
	c := newTestClient(t, gateway, web.RequestConfig{
		Headers: map[string]string{
			"X-Proxy-Token": "synthetic",
		},
		// The API defines the method and the body of its requests.
		Method: http.MethodPut,
		Body:   "synthetic",
	})

	require.NoError(t, c.Login(t.Context()))
	_, err := c.Instances(t.Context())
	require.NoError(t, err)
	_, err = c.SelectedStatistics(t.Context())
	require.NoError(t, err)
	require.NoError(t, c.Logout(t.Context()))
}

func TestClient_Errors(t *testing.T) {
	tests := map[string]struct {
		path       string
		status     int
		body       string
		wantPublic string
		wantError  string
	}{
		"wrong credentials": {
			path:       "/base/api/login",
			status:     http.StatusUnauthorized,
			body:       `{"message":"Unauthorized","httpStatusCode":401,"errorCode":0}`,
			wantPublic: "the gateway rejected the user name or password",
			wantError:  "/base/api/login' returned HTTP status code: 401 (Unauthorized)",
		},
		"no secure connection to the MDM": {
			path:       "/base/api/login",
			status:     http.StatusPreconditionRequired,
			wantPublic: "the gateway cannot open a secure connection to the MDM",
			wantError:  "/base/api/login' returned HTTP status code: 428",
		},
		"login page of another server": {
			path:       "/base/api/login",
			status:     http.StatusOK,
			body:       "<html><body>Welcome</body></html>",
			wantPublic: "the login response has no token; check that 'url' is the address of a ScaleIO gateway",
			wantError:  "/base/api/login'",
		},
		"empty login response": {
			path:       "/base/api/login",
			status:     http.StatusOK,
			wantPublic: "the login response has no token; check that 'url' is the address of a ScaleIO gateway",
			wantError:  "/base/api/login'",
		},
		"new token rejected": {
			path:       "/base/api/instances",
			status:     http.StatusUnauthorized,
			wantPublic: "the gateway rejected the token that it issued a moment ago",
			wantError:  "/base/api/instances' returned HTTP status code: 401",
		},
		"server error that quotes another status code": {
			path:      "/base/api/instances",
			status:    http.StatusInternalServerError,
			body:      `{"message":"query failed with error code: 401","httpStatusCode":500,"errorCode":0}`,
			wantError: "HTTP status code: 500 (query failed with error code: 401)",
		},
		"server error without details": {
			path:      "/base/api/instances",
			status:    http.StatusBadGateway,
			body:      "<html></html>",
			wantError: "/base/api/instances' returned HTTP status code: 502 (Bad Gateway)",
		},
		"not JSON": {
			path:      "/base/api/instances",
			status:    http.StatusOK,
			body:      "<html></html>",
			wantError: "error on parsing response from",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			gateway := &fakeGateway{}
			c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == test.path {
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
					return
				}
				gateway.ServeHTTP(w, r)
			}), web.RequestConfig{})

			_, err := c.Instances(t.Context())

			require.ErrorContains(t, err, test.wantError)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

// A property that the query lacks reads as zero, and one that the model lacks is dropped. Neither fails.
func TestStatisticsQueryMatchesModel(t *testing.T) {
	models := map[string]reflect.Type{
		"System":      reflect.TypeFor[SystemStatistics](),
		"StoragePool": reflect.TypeFor[StoragePoolStatistics](),
		"Sdc":         reflect.TypeFor[SDCStatistics](),
	}
	require.Len(t, statisticsQuery.List, len(models))
	for _, object := range statisticsQuery.List {
		var decoded []string
		for _, field := range reflect.VisibleFields(models[object.Type]) {
			if !field.Anonymous {
				decoded = append(decoded, field.Tag.Get("json"))
			}
		}
		assert.ElementsMatch(t, decoded, object.Properties, object.Type)
	}
}

// fakeGateway answers under /base, and accepts only the token of the last login.
type fakeGateway struct {
	requiredHeader string
	loginStatus    int // fails the login when set

	token       string
	requests    []string
	connections atomic.Int32
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.requests = append(g.requests, r.Method+" "+r.URL.Path)
	if g.requiredHeader != "" && r.Header.Get(g.requiredHeader) == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if r.Method == http.MethodGet && r.ContentLength != 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	login := r.URL.Path == "/base/api/login"
	if login && g.loginStatus != 0 {
		w.WriteHeader(g.loginStatus)
		return
	}
	wantPassword := g.token
	if login {
		wantPassword = "password"
	}
	if user, password, _ := r.BasicAuth(); user != "user" || password == "" || password != wantPassword {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"Unauthorized","httpStatusCode":401,"errorCode":0}`)
		return
	}

	switch r.Method + " " + r.URL.Path {
	case "GET /base/api/login":
		g.token = "token"
		_, _ = io.WriteString(w, `"`+g.token+`"`)
	case "GET /base/api/logout":
		g.token = ""
	case "GET /base/api/instances":
		_, _ = io.WriteString(w, `{"storagePoolList":[{"id":"pool1"}],"sdcList":null}`)
	case "POST /base/api/instances/querySelectedStatistics":
		var query map[string]any
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") ||
			json.NewDecoder(r.Body).Decode(&query) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"Sdc":{"sdc1":{"numOfMappedVolumes":2}}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestClient(t *testing.T, handler http.Handler, cfg web.RequestConfig) *Client {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	if gateway, ok := handler.(*fakeGateway); ok {
		srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				gateway.connections.Add(1)
			}
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	cfg.URL = srv.URL + "/base"
	cfg.Username = "user"
	cfg.Password = "password"
	c, err := New(t.Context(), web.ClientConfig{}, cfg)
	require.NoError(t, err)
	return c
}
