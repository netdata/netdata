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

		// Without a scheme, net/url reads the user name as the scheme and does not see a password.
		for _, rawURL := range []string{"jdoe:x9k4@example.com/status", "http:/jdoe:x9k4@example.com/status"} {
			t.Run(constructor+", no host in "+rawURL, func(t *testing.T) {
				req, err := create(t, rawURL)

				require.ErrorContains(t, err, "the URL has no host")
				assert.Nil(t, req)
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

func TestRequestConfig_RedactedURL(t *testing.T) {
	tests := map[string]struct {
		url  string
		want string
	}{
		"no credentials":                       {url: "http://example.com:80/status?auto", want: "http://example.com:80/status?auto"},
		"user name":                            {url: "http://jdoe@example.com/status", want: "http://jdoe@example.com/status"},
		"user name and password":               {url: "http://jdoe:x9k4@example.com/status", want: "http://jdoe:xxxxx@example.com/status"},
		"no host":                              {url: "unix:///run/app.sock", want: "unix:///run/app.sock"},
		"no scheme":                            {url: "example.com/status", want: "example.com/status"},
		"no scheme, with credentials":          {url: "jdoe:x9k4@example.com/status", want: "<invalid URL>"},
		"cannot be parsed":                     {url: "http://example.com:80a", want: "http://example.com:80a"},
		"cannot be parsed, password has a %":   {url: "http://jdoe:x9%k4@example.com", want: "<invalid URL>"},
		"cannot be parsed, password has a '/'": {url: "http://jdoe:x9/k4@example.com", want: "<invalid URL>"},
		"empty":                                {url: "", want: ""},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := HTTPConfig{
				RequestConfig: RequestConfig{
					URL: test.url,
				},
			}

			assert.Equal(t, test.want, cfg.RedactedURL())
			assert.Equal(t, test.url, cfg.URL)
		})
	}
}

func TestParseURL(t *testing.T) {
	u, err := ParseURL("http://jdoe:x9k4@example.com/status")
	require.NoError(t, err)
	assert.Equal(t, "http://jdoe:x9k4@example.com/status", u.String())

	for name, password := range unparseablePasswords {
		t.Run(name, func(t *testing.T) {
			u, err := ParseURL("http://jdoe:" + password + "@example.com")

			require.ErrorContains(t, err, "URL cannot be parsed")
			assert.Nil(t, u)
			assertNoCredentials(t, err)
		})
	}

	t.Run("no credentials", func(t *testing.T) {
		_, err := ParseURL("http://example.com:80a")

		assert.ErrorContains(t, err, `invalid port ":80a" after host`)
	})
}
