// SPDX-License-Identifier: GPL-3.0-or-later

package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"

	"golang.org/x/net/http2"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

// ErrRedirectAttempted indicates that a redirect occurred.
var ErrRedirectAttempted = errors.New("redirect")

// ClientConfig is the configuration of the HTTPConfig client.
// This structure is not intended to be used directly as part of a module's configuration.
// Supported configuration file formats: YAML.
type ClientConfig struct {
	// ResponseBodyLimit sets the consumed-byte limit per response. Nonpositive
	// values use DefaultResponseBodyLimit. This is a library-only setting.
	ResponseBodyLimit confopt.ByteSize `yaml:"-" json:"-"`

	// Timeout specifies a time limit for requests made by this ClientConfig.
	// Default (zero value) is no timeout. Must be set before http.Client creation.
	Timeout confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`

	// NotFollowRedirect specifies the policy for handling redirects.
	// Default (zero value) is std http package default policy (stop after 10 consecutive requests).
	NotFollowRedirect bool `yaml:"not_follow_redirects,omitempty" json:"not_follow_redirects"`

	// ProxyURL specifies the URL of the proxy to use. An empty string means use the environment variables
	// HTTP_PROXY, HTTPS_PROXY and NO_PROXY (or the lowercase versions thereof) to get the URL.
	ProxyURL string `yaml:"proxy_url,omitempty" json:"proxy_url"`

	// ProxyUsername and ProxyPassword authenticate the client to the proxy, whether it comes from ProxyURL or from
	// the environment. When both are set they replace the credentials in the proxy URL. Only the proxy receives them.
	// A request for an http endpoint can replace them with its own Proxy-Authorization header.
	ProxyUsername string `yaml:"proxy_username,omitempty" json:"proxy_username"`
	ProxyPassword string `yaml:"proxy_password,omitempty" json:"proxy_password"`

	// TLSConfig specifies the TLS configuration.
	tlscfg.TLSConfig `yaml:",inline" json:""`

	// ForceHTTP2 sends every request over HTTP/2. These requests go directly to the endpoint: neither ProxyURL nor the
	// proxy environment variables apply to them.
	ForceHTTP2 bool `yaml:"force_http2,omitempty" json:"force_http2"`
}

// NewHTTPClient returns a configured client with bounded response bodies. TLS
// credential reads are scoped to construction and require no caller-owned reader.
func NewHTTPClient(ctx context.Context, cfg ClientConfig) (*http.Client, error) {
	var transport http.RoundTripper
	var err error

	if cfg.ForceHTTP2 {
		transport, err = newHTTP2Transport(ctx, cfg)
	} else {
		transport, err = NewHTTPTransport(ctx, cfg)
	}
	if err != nil {
		return nil, err
	}

	return NewHTTPClientWithTransport(cfg, transport), nil
}

// NewHTTPClientWithTransport applies the client policies and response-body bound
// to a supplied transport. Configure its dialing/TLS before calling this function.
// A nil transport uses http.DefaultTransport, as with a standard http.Client.
func NewHTTPClientWithTransport(cfg ClientConfig, transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = http.DefaultTransport
	}
	limit := responseBodyLimit(cfg.ResponseBodyLimit.Bytes())
	if policy, ok := transport.(interface{ ResponseBodyLimit() int64 }); ok {
		limit = min(limit, responseBodyLimit(policy.ResponseBodyLimit()))
	}
	return &http.Client{
		Timeout: cfg.Timeout.Duration(),
		Transport: &responseLimitTransport{
			base:  transport,
			limit: limit,
		},
		CheckRedirect: redirectFunc(cfg.NotFollowRedirect),
	}
}

// NewHTTPTransport builds a raw HTTP/1 transport with the shared TLS, proxy and
// timeout configuration. It does not limit bodies. Use NewHTTPClient normally;
// this builder supports pre-wrap customization and SDKs requiring *http.Transport.
// ForceHTTP2 is selected by NewHTTPClient and is not applied by this builder.
func NewHTTPTransport(ctx context.Context, cfg ClientConfig) (*http.Transport, error) {
	tlsConfig, err := tlscfg.NewTLSConfig(ctx, cfg.TLSConfig)
	if err != nil {
		return nil, fmt.Errorf("error on creating TLS config: %w", err)
	}

	proxy, err := proxyFunc(cfg)
	if err != nil {
		return nil, err
	}

	d := &net.Dialer{
		Timeout: cfg.Timeout.Duration(),
	}

	transport := &http.Transport{
		TLSClientConfig:     tlsConfig,
		DialContext:         d.DialContext,
		TLSHandshakeTimeout: cfg.Timeout.Duration(),
		Proxy:               proxy,
	}

	return transport, nil
}

func newHTTP2Transport(ctx context.Context, cfg ClientConfig) (*http2Transport, error) {
	tlsConfig, err := tlscfg.NewTLSConfig(ctx, cfg.TLSConfig)
	if err != nil {
		return nil, fmt.Errorf("error on creating TLS config: %w", err)
	}

	d := &net.Dialer{
		Timeout: cfg.Timeout.Duration(),
	}

	transport := &http2Transport{
		t2: &http2.Transport{
			TLSClientConfig: tlsConfig,
		},
		t2c: &http2.Transport{
			AllowHTTP: true,
			DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
				return d.DialContext(ctx, network, addr)
			},
			TLSClientConfig: tlsConfig,
		},
	}

	return transport, nil
}

type http2Transport struct {
	t2  *http2.Transport
	t2c *http2.Transport
}

func (t *http2Transport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	if req.URL.Scheme == "https" {
		return t.t2.RoundTrip(req)
	}
	return t.t2c.RoundTrip(req)
}

func (t *http2Transport) CloseIdleConnections() {
	t.t2.CloseIdleConnections()
	t.t2c.CloseIdleConnections()
}

func proxyFunc(cfg ClientConfig) (func(*http.Request) (*url.URL, error), error) {
	proxy := http.ProxyFromEnvironment
	if cfg.ProxyURL != "" {
		proxyURL, err := url.Parse(cfg.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("error on parsing proxy URL '%s': %w", cfg.ProxyURL, err)
		}
		proxy = http.ProxyURL(proxyURL)
	}

	if cfg.ProxyUsername == "" || cfg.ProxyPassword == "" {
		return proxy, nil
	}

	// The transport takes the proxy credentials from the proxy URL and sends them where the proxy reads them: in the
	// CONNECT request for an https endpoint, in the request itself for an http endpoint.
	credentials := url.UserPassword(cfg.ProxyUsername, cfg.ProxyPassword)
	return func(req *http.Request) (*url.URL, error) {
		proxyURL, err := proxy(req)
		if err != nil || proxyURL == nil {
			return nil, err
		}
		authenticated := *proxyURL
		authenticated.User = credentials
		if proxyReadsRequestCredentials(req, proxyURL) {
			// The transport would send a second header next to the one of the request.
			authenticated.User = nil
		}
		return &authenticated, nil
	}, nil
}

// proxyReadsRequestCredentials reports whether the proxy receives a Proxy-Authorization header set on the request. Only
// an HTTP proxy does, and only for an http endpoint: for https it reads the CONNECT request, not the request inside the
// tunnel. A SOCKS proxy does not read HTTP.
func proxyReadsRequestCredentials(req *http.Request, proxyURL *url.URL) bool {
	isHTTPProxy := proxyURL.Scheme == "http" || proxyURL.Scheme == "https"
	return isHTTPProxy && req.URL.Scheme == "http" && req.Header.Get("Proxy-Authorization") != ""
}

func redirectFunc(notFollow bool) func(req *http.Request, via []*http.Request) error {
	if notFollow {
		return func(_ *http.Request, _ []*http.Request) error { return ErrRedirectAttempted }
	}
	return nil
}
