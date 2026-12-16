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

var requestConstructors = map[string]func(t *testing.T, rawURL string) (*http.Request, error){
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

func TestNewHTTPRequest_InvalidURLHidesCredentials(t *testing.T) {
	for constructor, create := range requestConstructors {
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

// net/url parses these URLs but does not recognize the user name and password, so nothing would redact them later.
var unrecognizedCredentials = map[string]string{
	"no scheme":                             "jdoe:x9k4@example.com/x",
	"no slashes":                            "http:jdoe:x9k4@example.com/x",
	"backslashes":                           `http:\\jdoe:x9k4@example.com/x`,
	"one slash":                             "http:/jdoe:x9k4@example.com/x",
	"three slashes":                         "http:///jdoe:x9k4@example.com/x",
	"no colon":                              "http//jdoe:x9k4@example.com/x",
	"unknown scheme, one slash":             "htp:/jdoe:x9k4@example.com/x",
	"repeated scheme":                       "http://http://jdoe:x9k4@example.com/x",
	"repeated scheme, upper case":           "http://HTTP://jdoe:x9k4@example.com/x",
	"repeated scheme, one slash":            "https://http:/jdoe:x9k4@example.com/x",
	"repeated scheme, no colon":             "http://https//jdoe:x9k4@example.com/x",
	"no scheme, encoded '@' in password":    "jdoe:x9%40k4@example.com/x",
	"three slashes, no path after the host": "http:///jdoe:x9k4@example.com",
}

func TestNewHTTPRequest_RefusesUnrecognizedCredentials(t *testing.T) {
	for constructor, create := range requestConstructors {
		for name, rawURL := range unrecognizedCredentials {
			t.Run(constructor+", "+name, func(t *testing.T) {
				req, err := create(t, rawURL)

				require.Error(t, err)
				assert.Nil(t, req)
				assert.Contains(t, err.Error(), "must start with 'http://' or 'https://'")
				assertNoCredentials(t, err)
			})
		}
	}
}

func TestNewHTTPRequest_AcceptsAtSign(t *testing.T) {
	tests := map[string]struct {
		url      string
		wantPath string
	}{
		"credentials": {
			url:      "http://jdoe:x9k4@example.com",
			wantPath: "http://jdoe:x9k4@example.com/status",
		},
		"encoded password": {
			url:      "http://jdoe:x9%40k4@example.com",
			wantPath: "http://jdoe:x9%40k4@example.com/status",
		},
		"user name only": {
			url:      "https://jdoe@example.com/x",
			wantPath: "https://jdoe@example.com/x/status",
		},
		"credentials for a host named http": {
			url:      "http://jdoe:x9k4@http:80/x",
			wantPath: "http://jdoe:x9k4@http:80/x/status",
		},
		"path": {
			url:      "http://example.com:80/a:b@c",
			wantPath: "http://example.com:80/a:b@c/status",
		},
		"path of a host named http":        {url: "http://http/a@b", wantPath: "http://http/a@b/status"},
		"path of a host named https, port": {url: "http://https:443/a@b", wantPath: "http://https:443/a@b/status"},
		"query": {
			url:      "http://example.com?mail=a@b",
			wantPath: "http://example.com/status?mail=a@b",
		},
		"IPv6 host": {url: "http://[::1]:80/a@b", wantPath: "http://[::1]:80/a@b/status"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			req, err := requestConstructors["request"](t, test.url)
			require.NoError(t, err)
			assert.Equal(t, test.url, req.URL.String())

			req, err = requestConstructors["request with path"](t, test.url)
			require.NoError(t, err)
			assert.Equal(t, test.wantPath, req.URL.String())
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
		"no credentials":              {url: "http://example.com:80/status?auto", want: "http://example.com:80/status?auto"},
		"user name":                   {url: "http://jdoe@example.com/status", want: "http://jdoe@example.com/status"},
		"user name and password":      {url: "http://jdoe:x9k4@example.com/status", want: "http://jdoe:xxxxx@example.com/status"},
		"credentials without a host":  {url: "http://jdoe:x9k4@/status", want: "http://jdoe:xxxxx@/status"},
		"'@' in the path":             {url: "http://example.com/a@b", want: "http://example.com/a@b"},
		"no credentials, no host":     {url: "unix:///run/app.sock", want: "unix:///run/app.sock"},
		"no credentials, no scheme":   {url: "example.com/status", want: "example.com/status"},
		"no credentials, unparseable": {url: "http://example.com:80a", want: "http://example.com:80a"},
		"empty":                       {url: "", want: ""},
	}
	for name, password := range unparseablePasswords {
		tests[name] = struct{ url, want string }{url: "http://jdoe:" + password + "@example.com", want: "<invalid URL>"}
	}
	for name, rawURL := range unrecognizedCredentials {
		tests[name] = struct{ url, want string }{url: rawURL, want: "<invalid URL>"}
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

	for name, rawURL := range unrecognizedCredentials {
		t.Run(name, func(t *testing.T) {
			u, err := ParseURL(rawURL)

			require.ErrorContains(t, err, "must start with 'http://' or 'https://'")
			assert.Nil(t, u)
			assertNoCredentials(t, err)
		})
	}

	t.Run("no credentials", func(t *testing.T) {
		_, err := ParseURL("http://example.com:80a")

		assert.ErrorContains(t, err, `invalid port ":80a" after host`)
	})
}
