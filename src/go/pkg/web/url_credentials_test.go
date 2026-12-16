// SPDX-License-Identifier: GPL-3.0-or-later

package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Passwords that make a URL invalid. The cause of each parse error quotes a part of the password.
var unparseablePasswords = map[string]string{
	"password with a percent sign": "x9%k4",
	"password with a slash":        "x9/k4",
}

func assertNoCredentials(t *testing.T, err error) {
	t.Helper()

	for _, part := range []string{"jdoe", "x9", "k4"} {
		assert.NotContains(t, err.Error(), part)
	}
}

func TestNewHTTPClient_InvalidProxyURLHidesCredentials(t *testing.T) {
	for name, password := range unparseablePasswords {
		t.Run(name, func(t *testing.T) {
			client, err := NewHTTPClient(t.Context(), ClientConfig{
				ProxyURL: "http://jdoe:" + password + "@proxy.example.com:3128",
			})

			require.Error(t, err)
			assert.Nil(t, client)
			assert.Contains(t, err.Error(), "proxy_url")
			assertNoCredentials(t, err)
		})
	}
}

func TestNewHTTPRequest_InvalidURLHidesCredentials(t *testing.T) {
	newRequest := map[string]func(t *testing.T, rawURL string) (*http.Request, error){
		"request": func(t *testing.T, rawURL string) (*http.Request, error) {
			return NewHTTPRequest(t.Context(), RequestConfig{
				URL: rawURL,
			})
		},
		"request with path": func(t *testing.T, rawURL string) (*http.Request, error) {
			return NewHTTPRequestWithPath(t.Context(), RequestConfig{
				URL: rawURL,
			}, "/status")
		},
	}

	for constructor, create := range newRequest {
		for name, password := range unparseablePasswords {
			t.Run(constructor+", "+name, func(t *testing.T) {
				req, err := create(t, "http://jdoe:"+password+"@example.com")

				require.Error(t, err)
				assert.Nil(t, req)
				assert.Contains(t, err.Error(), "URL cannot be parsed")
				assertNoCredentials(t, err)
			})
		}

		t.Run(constructor+", no credentials", func(t *testing.T) {
			_, err := create(t, "http://example.com:80a")

			assert.ErrorContains(t, err, `invalid port ":80a" after host`)
		})
	}
}

func TestClient_RequestErrorHidesPassword(t *testing.T) {
	tests := map[string]struct {
		status    int
		closed    bool
		onNokCode func(*http.Response) (bool, error)
		wantErr   string
	}{
		"request fails": {
			closed:  true,
			wantErr: "error on HTTP request",
		},
		"unexpected status": {
			status:  http.StatusUnauthorized,
			wantErr: "returned HTTP status code: 401",
		},
		"unexpected status with a callback error": {
			status:    http.StatusUnauthorized,
			onNokCode: func(*http.Response) (bool, error) { return false, errors.New("denied") },
			wantErr:   "returned HTTP status code: 401 (denied)",
		},
		"invalid response": {
			status:  http.StatusOK,
			wantErr: "error on parsing response",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
			}))
			defer srv.Close()

			endpoint, err := url.Parse(srv.URL)
			require.NoError(t, err)
			endpoint.User = url.UserPassword("jdoe", "x9k4")

			if test.closed {
				srv.Close()
			}

			req, err := NewHTTPRequest(t.Context(), RequestConfig{
				URL: endpoint.String(),
			})
			require.NoError(t, err)

			err = DoHTTP(srv.Client()).OnNokCode(test.onNokCode).Request(req, func(body io.Reader) error {
				return json.NewDecoder(body).Decode(&struct{}{})
			})

			require.ErrorContains(t, err, test.wantErr)
			assert.Contains(t, err.Error(), endpoint.Host)
			assert.NotContains(t, err.Error(), "x9k4")
		})
	}
}
