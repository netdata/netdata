// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

const emptySummary = `{"took":0}`

func TestAPIClient_Session(t *testing.T) {
	const (
		login   = "POST /api/auth"
		check   = "GET /api/auth"
		summary = "GET /api/stats/summary"
	)
	tests := map[string]struct {
		pihole        fakePihole
		betweenPolls  func(*fakePihole)
		wantFirstPoll []string
		wantNextPoll  []string
	}{
		"reuses the session": {
			wantFirstPoll: []string{login, summary},
			wantNextPoll:  []string{check, summary},
		},
		"renews a session that ended": {
			betweenPolls:  func(p *fakePihole) { p.sessionID = "" },
			wantFirstPoll: []string{login, summary},
			wantNextPoll:  []string{check, login, summary},
		},
		"Pi-hole without a password": {
			pihole: fakePihole{
				noPassword: true,
			},
			wantFirstPoll: []string{login, summary},
			wantNextPoll:  []string{login, summary},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			pihole := &test.pihole
			pihole.summary = emptySummary
			c := newTestClient(t, pihole, web.RequestConfig{})

			_, err := c.fetchSummary(t.Context())
			require.NoError(t, err)
			assert.Equal(t, test.wantFirstPoll, pihole.requests)

			if test.betweenPolls != nil {
				test.betweenPolls(pihole)
			}
			pihole.requests = nil
			_, err = c.fetchSummary(t.Context())
			require.NoError(t, err)
			assert.Equal(t, test.wantNextPoll, pihole.requests)
		})
	}
}

func TestAPIClient_Close(t *testing.T) {
	const logout = "DELETE /api/auth"
	tests := map[string]struct {
		pihole       fakePihole
		login        bool
		beforeClose  func(*fakePihole)
		wantRequests []string
		wantErr      string
	}{
		"logs out": {
			login:        true,
			wantRequests: []string{logout},
		},
		"session that Pi-hole already ended": {
			login:        true,
			beforeClose:  func(p *fakePihole) { p.sessionID = "" },
			wantRequests: []string{logout},
		},
		"Pi-hole without a password": {
			pihole: fakePihole{noPassword: true},
			login:  true,
		},
		"without a login": {},
		"failed logout": {
			login:        true,
			beforeClose:  func(p *fakePihole) { p.requiredHeader = "X-Proxy-Token" },
			wantRequests: []string{logout},
			wantErr:      "log out: DELETE",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			pihole := &test.pihole
			pihole.summary = emptySummary
			c := newTestClient(t, pihole, web.RequestConfig{})
			if test.login {
				_, err := c.fetchSummary(t.Context())
				require.NoError(t, err)
			}
			if test.beforeClose != nil {
				test.beforeClose(pihole)
			}
			pihole.requests = nil

			err := c.close(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.NoError(t, c.close(t.Context()), "a job can clean up more than once")
			assert.Equal(t, test.wantRequests, pihole.requests)
		})
	}
}

func TestAPIClient_CloseWithoutReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pihole := &fakePihole{
			summary: emptySummary,
		}
		c, err := newAPIClient(t.Context(), web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				URL:      "http://192.0.2.1",
				Password: "synthetic",
			},
		})
		require.NoError(t, err)
		c.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodDelete {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			w := httptest.NewRecorder()
			pihole.ServeHTTP(w, r)
			resp := w.Result()
			resp.Request = r
			return resp, nil
		})
		_, err = c.fetchSummary(t.Context())
		require.NoError(t, err)

		// The job manager sets no deadline, and the client of this job has no timeout.
		assert.ErrorIs(t, c.close(context.Background()), context.DeadlineExceeded)
	})
}

func TestAPIClient_KeepsSessionAfterFailedCheck(t *testing.T) {
	pihole := &fakePihole{
		summary: emptySummary,
	}
	c := newTestClient(t, pihole, web.RequestConfig{})
	_, err := c.fetchSummary(t.Context())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.fetchSummary(ctx)
	require.ErrorIs(t, err, context.Canceled)

	pihole.requests = nil
	_, err = c.fetchSummary(t.Context())
	require.NoError(t, err)
	assert.NotContains(t, pihole.requests, "POST /api/auth")
}

func TestAPIClient_RequestConfig(t *testing.T) {
	pihole := &fakePihole{
		summary:        emptySummary,
		requiredHeader: "X-Proxy-Token",
	}
	c := newTestClient(t, pihole, web.RequestConfig{
		Headers: map[string]string{"X-Proxy-Token": "synthetic"},
		// The API defines the method and the body of its requests.
		Method: http.MethodPut,
		Body:   "synthetic",
	})

	for range 2 {
		_, err := c.fetchSummary(t.Context())
		require.NoError(t, err)
	}
}

func TestAPIClient_Redirect(t *testing.T) {
	const lostPassword = "a redirect dropped the password from the login request; " +
		"set 'url' to the address that it leads to"
	tests := map[string]struct {
		status     int
		wantPublic string
	}{
		"301 drops the password": {
			status:     http.StatusMovedPermanently,
			wantPublic: lostPassword,
		},
		"302 drops the password": {
			status:     http.StatusFound,
			wantPublic: lostPassword,
		},
		"307 keeps the password": {
			status: http.StatusTemporaryRedirect,
		},
		"308 keeps the password": { // Pi-hole redirects HTTP to HTTPS with it
			status: http.StatusPermanentRedirect,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.Handle("/pihole/", http.StripPrefix("/pihole", &fakePihole{
				summary: emptySummary,
			}))
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/pihole"+r.URL.Path, test.status)
			})
			c := newTestClient(t, mux, web.RequestConfig{})

			_, err := c.fetchSummary(t.Context())

			if test.wantPublic == "" {
				require.NoError(t, err)
				return
			}
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

func TestAPIClient_Errors(t *testing.T) {
	tests := map[string]struct {
		path       string
		status     int
		body       string
		wantError  string
		wantPublic string
	}{
		"wrong password": {
			path:   urlPathAuth,
			status: http.StatusUnauthorized,
			body: `{"session":{"valid":false,"totp":false,"sid":null,"validity":-1,"message":"password incorrect"},` +
				`"took":0.05}`,
			wantError:  "/api/auth' returned HTTP status code: 401 (password incorrect)",
			wantPublic: "Pi-hole rejected the login; check the password",
		},
		"two-factor authentication": {
			path:      urlPathAuth,
			status:    http.StatusBadRequest,
			body:      `{"error":{"key":"bad_request","message":"No 2FA token found in JSON payload","hint":null},"took":0.05}`,
			wantError: "/api/auth' returned HTTP status code: 400 (No 2FA token found in JSON payload)",
			wantPublic: "Pi-hole did not accept the login request; set an app password if it uses two-factor authentication, " +
				"and leave '/admin' out of 'url'",
		},
		"too many sessions": {
			path:   urlPathAuth,
			status: http.StatusTooManyRequests,
			body: `{"error":{"key":"api_seats_exceeded","message":"API seats exceeded",` +
				`"hint":"increase webserver.api.max_sessions"},"took":0.05}`,
			wantError:  "/api/auth' returned HTTP status code: 429 (API seats exceeded)",
			wantPublic: "Pi-hole accepts no login for now: it has too many sessions or login attempts",
		},
		"server without the API": {
			path:       urlPathAuth,
			status:     http.StatusNotFound,
			body:       "<html></html>",
			wantError:  "/api/auth' returned HTTP status code: 404 (Not Found)",
			wantPublic: notPiholeMessage,
		},
		"page of another server": {
			path:       urlPathAuth,
			status:     http.StatusOK,
			body:       "<html></html>",
			wantError:  "error on parsing response from",
			wantPublic: notPiholeMessage,
		},
		"login reply of another API": {
			path:       urlPathAuth,
			status:     http.StatusOK,
			body:       `{}`,
			wantError:  "log in: " + notPiholeMessage,
			wantPublic: notPiholeMessage,
		},
		"proxy error at login": {
			path:      urlPathAuth,
			status:    http.StatusBadGateway,
			wantError: "/api/auth' returned HTTP status code: 502 (Bad Gateway)",
		},
		"proxy error": {
			path:      urlPathSummary,
			status:    http.StatusBadGateway,
			wantError: "/api/stats/summary' returned HTTP status code: 502 (Bad Gateway)",
		},
		"invalid statistics": {
			path:      urlPathSummary,
			status:    http.StatusOK,
			body:      `{`,
			wantError: "get statistics: error on parsing response from",
		},
		"statistics of another API": {
			path:       urlPathSummary,
			status:     http.StatusOK,
			body:       `{"queries":{"total":23}}`,
			wantError:  notPiholeMessage,
			wantPublic: notPiholeMessage,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			pihole := &fakePihole{}
			c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == test.path {
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
					return
				}
				pihole.ServeHTTP(w, r)
			}), web.RequestConfig{})

			_, err := c.fetchSummary(t.Context())

			require.ErrorContains(t, err, test.wantError)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

// fakePihole answers like Pi-hole FTL v6.9.1. It accepts the password "synthetic" and the session of the last login.
type fakePihole struct {
	noPassword     bool // accepts every request, and creates no sessions
	requiredHeader string
	summary        string

	sessionID string
	requests  []string
}

func (p *fakePihole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	request := r.Method + " " + r.URL.Path
	p.requests = append(p.requests, request)
	if p.requiredHeader != "" && r.Header.Get(p.requiredHeader) == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if request == "POST /api/auth" {
		p.login(w, r)
		return
	}
	if r.ContentLength != 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !p.noPassword && (p.sessionID == "" || r.Header.Get("X-FTL-SID") != p.sessionID) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch request {
	case "GET /api/auth":
		_, _ = io.WriteString(w, `{"session":{"valid":true},"took":0}`)
	case "DELETE /api/auth":
		p.sessionID = ""
		w.WriteHeader(http.StatusNoContent)
	case "GET /api/stats/summary":
		_, _ = io.WriteString(w, p.summary)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (p *fakePihole) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	err := json.NewDecoder(r.Body).Decode(&body)
	switch {
	case err != nil:
		w.WriteHeader(http.StatusBadRequest)
	case p.noPassword:
		_, _ = io.WriteString(w, `{"session":{"valid":true,"sid":null,"message":"password incorrect"},"took":0}`)
	case body.Password != "synthetic":
		w.WriteHeader(http.StatusUnauthorized)
	default:
		p.sessionID = "KSeYl9auu9UWj2hjUKH/cA="
		_, _ = io.WriteString(w, `{"session":{"valid":true,"sid":"KSeYl9auu9UWj2hjUKH/cA="},"took":0}`)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTestClient(t *testing.T, handler http.Handler, cfg web.RequestConfig) *apiClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cfg.URL = srv.URL
	cfg.Password = "synthetic"
	c, err := newAPIClient(t.Context(), web.HTTPConfig{
		RequestConfig: cfg,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.close(context.Background()) })
	return c
}
