// SPDX-License-Identifier: GPL-3.0-or-later

package web

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

const (
	// The proxy environment variables never apply to loopback addresses, so proxied requests use a name
	// that only the test proxy can resolve.
	proxiedHTTPURL  = "http://origin.test/"
	proxiedHTTPSURL = "https://origin.test/"

	// Stand for the address the test endpoint listens on.
	directHTTPURL  = "http"
	directHTTPSURL = "https"

	envProxyTargetURL = "NETDATA_TEST_PROXY_TARGET_URL"
)

// proxyExchange is what the proxy and the endpoint received for one client call.
type proxyExchange struct {
	Status int
	// Proxy holds "METHOD credentials" of every request the proxy received.
	Proxy []string
	// Endpoint holds the proxy credentials of every request the endpoint received.
	Endpoint []string
}

func TestHTTPClient_ProxyCredentials(t *testing.T) {
	tests := map[string]struct {
		url           string
		proxyUserinfo string
		noProxy       bool
		forceHTTP2    bool
		username      string
		password      string
		header        string
		want          proxyExchange
	}{
		"http endpoint, credentials in options": {
			url:      proxiedHTTPURL,
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET job:secret"},
				Endpoint: []string{""},
			},
		},
		"https endpoint, credentials in options": {
			url:      proxiedHTTPSURL,
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"CONNECT job:secret"},
				Endpoint: []string{""},
			},
		},
		"http endpoint, credentials in proxy URL": {
			url:           proxiedHTTPURL,
			proxyUserinfo: "url:secret@",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET url:secret"},
				Endpoint: []string{""},
			},
		},
		"https endpoint, credentials in proxy URL": {
			url:           proxiedHTTPSURL,
			proxyUserinfo: "url:secret@",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"CONNECT url:secret"},
				Endpoint: []string{""},
			},
		},
		"http endpoint, options replace credentials in proxy URL": {
			url:           proxiedHTTPURL,
			proxyUserinfo: "url:secret@",
			username:      "job",
			password:      "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET job:secret"},
				Endpoint: []string{""},
			},
		},
		"https endpoint, options replace credentials in proxy URL": {
			url:           proxiedHTTPSURL,
			proxyUserinfo: "url:secret@",
			username:      "job",
			password:      "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"CONNECT job:secret"},
				Endpoint: []string{""},
			},
		},
		"http endpoint, the request's own header replaces the options": {
			url:      proxiedHTTPURL,
			username: "job",
			password: "secret",
			header:   "own:secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET own:secret"},
				Endpoint: []string{""},
			},
		},
		"http endpoint, the request's own header replaces the options and the proxy URL": {
			url:           proxiedHTTPURL,
			proxyUserinfo: "url:secret@",
			username:      "job",
			password:      "secret",
			header:        "own:secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET own:secret"},
				Endpoint: []string{""},
			},
		},
		"https endpoint, the proxy cannot read the request's own header": {
			url:      proxiedHTTPSURL,
			username: "job",
			password: "secret",
			header:   "own:secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"CONNECT job:secret"},
				Endpoint: []string{"own:secret"},
			},
		},
		"redirect from http to https": {
			url:      proxiedHTTPURL + "redirect",
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET job:secret", "CONNECT job:secret"},
				Endpoint: []string{"", ""},
			},
		},
		"username without password is not used": {
			url:      proxiedHTTPURL,
			username: "job",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET "},
				Endpoint: []string{""},
			},
		},
		"http endpoint without proxy": {
			url:      directHTTPURL,
			noProxy:  true,
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Endpoint: []string{""},
			},
		},
		"https endpoint without proxy": {
			url:      directHTTPSURL,
			noProxy:  true,
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Endpoint: []string{""},
			},
		},
		"forced HTTP/2 does not use the proxy": {
			url:        directHTTPSURL,
			forceHTTP2: true,
			username:   "job",
			password:   "secret",
			want: proxyExchange{
				Status:   200,
				Endpoint: []string{""},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			env := newProxyTestEnv(t)

			cfg := HTTPConfig{}
			cfg.URL = test.url
			cfg.ProxyUsername = test.username
			cfg.ProxyPassword = test.password
			cfg.ForceHTTP2 = test.forceHTTP2
			if test.header != "" {
				cfg.Headers = map[string]string{
					"Proxy-Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(test.header)),
				}
			}
			if !test.noProxy {
				cfg.ProxyURL = env.proxyURL(test.proxyUserinfo)
			}
			switch test.url {
			case directHTTPURL:
				cfg.URL = env.httpEndpoint.URL
			case directHTTPSURL:
				cfg.URL = env.httpsEndpoint.URL
			}

			status, err := doProxyTestRequest(t.Context(), cfg)
			require.NoError(t, err)

			assert.Equal(t, test.want, env.exchange(status))
		})
	}
}

// The standard library reads the proxy environment variables once per process, so each case runs in its own process.
func TestHTTPClient_ProxyCredentialsFromEnvironment(t *testing.T) {
	if target := os.Getenv(envProxyTargetURL); target != "" {
		cfg := HTTPConfig{}
		cfg.URL = target
		cfg.ProxyUsername = os.Getenv(envProxyTargetURL + "_USERNAME")
		cfg.ProxyPassword = os.Getenv(envProxyTargetURL + "_PASSWORD")
		status, err := doProxyTestRequest(t.Context(), cfg)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
		return
	}

	tests := map[string]struct {
		url      string
		userinfo string
		username string
		password string
		want     proxyExchange
	}{
		"http endpoint, credentials in options": {
			url:      proxiedHTTPURL,
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET job:secret"},
				Endpoint: []string{""},
			},
		},
		"https endpoint, credentials in options": {
			url:      proxiedHTTPSURL,
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"CONNECT job:secret"},
				Endpoint: []string{""},
			},
		},
		"https endpoint, credentials in environment": {
			url:      proxiedHTTPSURL,
			userinfo: "env:secret@",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"CONNECT env:secret"},
				Endpoint: []string{""},
			},
		},
		"http endpoint, options replace credentials in environment": {
			url:      proxiedHTTPURL,
			userinfo: "env:secret@",
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"GET job:secret"},
				Endpoint: []string{""},
			},
		},
		"https endpoint, options replace credentials in environment": {
			url:      proxiedHTTPSURL,
			userinfo: "env:secret@",
			username: "job",
			password: "secret",
			want: proxyExchange{
				Status:   200,
				Proxy:    []string{"CONNECT job:secret"},
				Endpoint: []string{""},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			env := newProxyTestEnv(t)
			self, err := os.Executable()
			require.NoError(t, err)

			cmd := exec.CommandContext(t.Context(), self, "-test.run=^"+strings.Split(t.Name(), "/")[0]+"$")
			cmd.Env = append(slices.DeleteFunc(os.Environ(), isProxyVariable),
				"HTTP_PROXY="+env.proxyURL(test.userinfo),
				"HTTPS_PROXY="+env.proxyURL(test.userinfo),
				envProxyTargetURL+"="+test.url,
				envProxyTargetURL+"_USERNAME="+test.username,
				envProxyTargetURL+"_PASSWORD="+test.password,
			)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))

			assert.Equal(t, test.want, env.exchange(http.StatusOK))
		})
	}
}

func isProxyVariable(kv string) bool {
	name, _, _ := strings.Cut(kv, "=")
	switch strings.ToUpper(name) {
	case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "REQUEST_METHOD":
		return true
	}
	return false
}

func doProxyTestRequest(ctx context.Context, cfg HTTPConfig) (int, error) {
	cfg.Timeout = confopt.Duration(5 * time.Second)
	cfg.TLSConfig = tlscfg.TLSConfig{
		InsecureSkipVerify: true,
	}

	client, err := NewHTTPClient(ctx, cfg.ClientConfig)
	if err != nil {
		return 0, err
	}
	defer client.CloseIdleConnections()

	req, err := NewHTTPRequest(ctx, cfg.RequestConfig)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer CloseBody(resp)
	return resp.StatusCode, nil
}

// proxyTestEnv is a forward proxy in front of one endpoint that listens on HTTP and HTTPS.
type proxyTestEnv struct {
	proxy         *httptest.Server
	httpEndpoint  *httptest.Server
	httpsEndpoint *httptest.Server

	mu       sync.Mutex
	recorded proxyExchange
}

func newProxyTestEnv(t *testing.T) *proxyTestEnv {
	t.Helper()
	env := &proxyTestEnv{}
	env.httpEndpoint = httptest.NewServer(http.HandlerFunc(env.serveEndpoint))
	t.Cleanup(env.httpEndpoint.Close)
	env.httpsEndpoint = httptest.NewUnstartedServer(http.HandlerFunc(env.serveEndpoint))
	env.httpsEndpoint.EnableHTTP2 = true
	env.httpsEndpoint.StartTLS()
	t.Cleanup(env.httpsEndpoint.Close)
	env.proxy = httptest.NewServer(http.HandlerFunc(env.serveProxy))
	t.Cleanup(env.proxy.Close)
	return env
}

func (e *proxyTestEnv) proxyURL(userinfo string) string {
	return "http://" + userinfo + e.proxy.Listener.Addr().String()
}

func (e *proxyTestEnv) exchange(status int) proxyExchange {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recorded.Status = status
	return e.recorded
}

func (e *proxyTestEnv) serveEndpoint(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.recorded.Endpoint = append(e.recorded.Endpoint, proxyCredentials(r))
	e.mu.Unlock()

	if r.URL.Path == "/redirect" {
		http.Redirect(w, r, proxiedHTTPSURL, http.StatusFound)
	}
}

func (e *proxyTestEnv) serveProxy(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.recorded.Proxy = append(e.recorded.Proxy, r.Method+" "+proxyCredentials(r))
	e.mu.Unlock()

	if r.Method == http.MethodConnect {
		e.tunnel(w)
		return
	}

	req := r.Clone(r.Context())
	req.RequestURI = ""
	req.URL.Host = e.httpEndpoint.Listener.Addr().String()
	req.Header.Del("Proxy-Authorization")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if location := resp.Header.Get("Location"); location != "" {
		w.Header().Set("Location", location)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (e *proxyTestEnv) tunnel(w http.ResponseWriter) {
	upstream, err := net.Dial("tcp", e.httpsEndpoint.Listener.Addr().String())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = upstream.Close() }()

	// Take over the connection before replying: the client starts TLS as soon as it reads the reply, and the server
	// must not buffer any of it.
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}

	go func() {
		_, _ = io.Copy(upstream, conn)
		_ = upstream.Close()
	}()
	_, _ = io.Copy(conn, upstream)
}

// proxyCredentials returns the decoded proxy credentials of every Proxy-Authorization header, joined with a comma.
func proxyCredentials(r *http.Request) string {
	var creds []string
	for _, v := range r.Header.Values("Proxy-Authorization") {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(v, "Basic "))
		if err != nil {
			decoded = []byte("invalid")
		}
		creds = append(creds, string(decoded))
	}
	return strings.Join(creds, ",")
}
