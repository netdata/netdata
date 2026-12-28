// SPDX-License-Identifier: GPL-3.0-or-later

package client

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

func TestClient_Session(t *testing.T) {
	appliance := &fakeAppliance{}
	c, _ := newTestClient(t, appliance, web.RequestConfig{})

	require.NoError(t, c.EnsureSession(t.Context()))
	require.NoError(t, c.EnsureSession(t.Context()))
	state, err := c.Health(t.Context(), DatabaseStorage)
	require.NoError(t, err)
	assert.Equal(t, "green", state)
	require.NoError(t, c.Close(t.Context()))
	require.NoError(t, c.Close(t.Context()))

	assert.Equal(t, []string{
		"POST /base/rest/com/vmware/cis/session",
		"POST /base/rest/com/vmware/cis/session?~action=get",
		"GET /base/rest/appliance/health/database-storage",
		"DELETE /base/rest/com/vmware/cis/session",
	}, appliance.requests)
}

func TestClient_RenewsEndedSession(t *testing.T) {
	appliance := &fakeAppliance{}
	c, connections := newTestClient(t, appliance, web.RequestConfig{})
	require.NoError(t, c.EnsureSession(t.Context()))

	for range 3 {
		appliance.sessionID = ""
		require.NoError(t, c.EnsureSession(t.Context()))
		_, err := c.Health(t.Context(), System)
		require.NoError(t, err)
	}

	assert.EqualValues(t, 1, connections.Load(), "a rejected request must not hold its connection")
}

func TestClient_LogsInAfterFailedRenewal(t *testing.T) {
	appliance := &fakeAppliance{}
	c, _ := newTestClient(t, appliance, web.RequestConfig{})
	require.NoError(t, c.EnsureSession(t.Context()))

	appliance.sessionID = ""
	appliance.loginStatus = http.StatusServiceUnavailable
	require.ErrorContains(t, c.EnsureSession(t.Context()), "log in: ")

	appliance.loginStatus = 0
	appliance.requests = nil
	require.NoError(t, c.EnsureSession(t.Context()))
	assert.Equal(t, []string{"POST /base/rest/com/vmware/cis/session"}, appliance.requests)
}

func TestClient_KeepsSessionAfterFailedCheck(t *testing.T) {
	appliance := &fakeAppliance{}
	c, _ := newTestClient(t, appliance, web.RequestConfig{})
	require.NoError(t, c.EnsureSession(t.Context()))

	appliance.checkStatus = http.StatusServiceUnavailable
	require.ErrorContains(t, c.EnsureSession(t.Context()), "check session: ")

	appliance.checkStatus = 0
	appliance.requests = nil
	require.NoError(t, c.EnsureSession(t.Context()))
	assert.Equal(t, []string{"POST /base/rest/com/vmware/cis/session?~action=get"}, appliance.requests)
}

func TestClient_RequestConfig(t *testing.T) {
	appliance := &fakeAppliance{
		requiredHeader: "X-Proxy-Token",
	}
	c, _ := newTestClient(t, appliance, web.RequestConfig{
		Headers: map[string]string{
			"X-Proxy-Token": "synthetic",
		},
		// The API defines the method, the body and the authentication of its requests.
		Method:          http.MethodPut,
		Body:            "synthetic",
		BearerTokenFile: "testdata/missing-token",
	})

	require.NoError(t, c.EnsureSession(t.Context()))
	require.NoError(t, c.EnsureSession(t.Context()))
	_, err := c.Health(t.Context(), System)
	require.NoError(t, err)
	require.NoError(t, c.Close(t.Context()))
}

func TestClient_KeepsConnectionsOfParallelRequests(t *testing.T) {
	components := []Component{
		System, ApplianceManagement, Load, Memory, Swap, DatabaseStorage, Storage, SoftwarePackages,
	}
	// The appliance answers only when all requests of a round have arrived, so each of them needs its own connection.
	var arrived sync.WaitGroup
	c, connections := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived.Done()
		arrived.Wait()
		_, _ = io.WriteString(w, `{"value":"green"}`)
	}), web.RequestConfig{})

	for range 3 {
		arrived.Add(len(components))
		var wg sync.WaitGroup
		for _, component := range components {
			wg.Go(func() {
				_, err := c.Health(t.Context(), component)
				assert.NoError(t, err)
			})
		}
		wg.Wait()
	}

	assert.EqualValues(t, len(components), connections.Load())
}

func TestClient_Errors(t *testing.T) {
	const (
		urlPathLogin  = "/base/rest/com/vmware/cis/session"
		urlPathSystem = "/base/rest/appliance/health/system"

		noSession = "the server did not create a session; check that 'url' is the base address of a vCenter Server Appliance"
	)
	tests := map[string]struct {
		path       string
		status     int
		body       string
		wantPublic string
		wantError  string
	}{
		"wrong credentials": {
			path:   urlPathLogin,
			status: http.StatusUnauthorized,
			body: `{"type":"com.vmware.vapi.std.errors.unauthenticated","value":{"messages":[` +
				`{"args":[],"default_message":"Authentication required.","id":"com.vmware.vapi.endpoint"}]}}`,
			wantPublic: "the appliance rejected the username or password",
			wantError:  urlPathLogin + "' returned HTTP status code: 401 (Authentication required.)",
		},
		"another server without the login path": {
			path:       urlPathLogin,
			status:     http.StatusNotFound,
			body:       "<html></html>",
			wantPublic: noSession,
			wantError:  urlPathLogin + "' returned HTTP status code: 404 (Not Found)",
		},
		"page of another server": {
			path:       urlPathLogin,
			status:     http.StatusOK,
			body:       "<html><body>Welcome</body></html>",
			wantPublic: noSession,
			wantError:  urlPathLogin + "': no session ID",
		},
		"login response without a session": {
			path:       urlPathLogin,
			status:     http.StatusOK,
			body:       `{"value":""}`,
			wantPublic: noSession,
			wantError:  urlPathLogin + "': no session ID",
		},
		"server error at login": {
			path:      urlPathLogin,
			status:    http.StatusInternalServerError,
			body:      `{"value":"error"}`,
			wantError: urlPathLogin + "' returned HTTP status code: 500 (Internal Server Error)",
		},
		"server error with an empty message": {
			path:      urlPathLogin,
			status:    http.StatusInternalServerError,
			body:      `{"type":"com.vmware.vapi.std.errors.error","value":{"messages":[{"default_message":""}]}}`,
			wantError: urlPathLogin + "' returned HTTP status code: 500 (Internal Server Error)",
		},
		"no permission": {
			path:       urlPathSystem,
			status:     http.StatusForbidden,
			body:       `{"type":"com.vmware.vapi.std.errors.unauthorized","value":{"messages":[]}}`,
			wantPublic: "the user has no permission to read the health of the appliance",
			wantError:  urlPathSystem + "' returned HTTP status code: 403 (Forbidden)",
		},
		"health is not JSON": {
			path:      urlPathSystem,
			status:    http.StatusOK,
			body:      "<html></html>",
			wantError: "error on parsing response from",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			appliance := &fakeAppliance{}
			c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == test.path {
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
					return
				}
				appliance.ServeHTTP(w, r)
			}), web.RequestConfig{})

			err := c.EnsureSession(t.Context())
			if err == nil {
				_, err = c.Health(t.Context(), System)
			}

			require.ErrorContains(t, err, test.wantError)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

// fakeAppliance answers under /base, and accepts only the session of the last login.
type fakeAppliance struct {
	requiredHeader string
	loginStatus    int // fails the login when set
	checkStatus    int // fails the session check when set

	sessionID string
	requests  []string
}

func (a *fakeAppliance) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.requests = append(a.requests, r.Method+" "+r.URL.RequestURI())
	if a.requiredHeader != "" && r.Header.Get(a.requiredHeader) == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.ContentLength != 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	urlPath, ok := strings.CutPrefix(r.URL.RequestURI(), "/base/rest")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	request := r.Method + " " + urlPath

	if request == "POST /com/vmware/cis/session" {
		user, password, _ := r.BasicAuth()
		switch {
		case a.loginStatus != 0:
			w.WriteHeader(a.loginStatus)
		case user != "user" || password != "password":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			a.sessionID = "session"
			_, _ = io.WriteString(w, `{"value":"session"}`)
		}
		return
	}

	if a.sessionID == "" || r.Header.Get("vmware-api-session-id") != a.sessionID {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case request == "POST /com/vmware/cis/session?~action=get":
		if a.checkStatus != 0 {
			w.WriteHeader(a.checkStatus)
			return
		}
		_, _ = io.WriteString(w, `{"value":{"user":"user"}}`)
	case request == "DELETE /com/vmware/cis/session":
		a.sessionID = ""
	case strings.HasPrefix(request, "GET /appliance/health/"):
		_, _ = io.WriteString(w, `{"value":"green"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// newTestClient also returns the number of connections that the client opened. The URL has a trailing slash, as users copy
// it from a browser.
func newTestClient(t *testing.T, handler http.Handler, cfg web.RequestConfig) (*Client, *atomic.Int32) {
	t.Helper()
	var connections atomic.Int32
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	cfg.URL = srv.URL + "/base/"
	cfg.Username = "user"
	cfg.Password = "password"
	c, err := New(t.Context(), web.ClientConfig{}, cfg)
	require.NoError(t, err)
	return c, &connections
}
