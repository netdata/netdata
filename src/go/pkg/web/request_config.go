// SPDX-License-Identifier: GPL-3.0-or-later

package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/credentialfile"
	"github.com/netdata/netdata/go/plugins/pkg/executable"
	"github.com/netdata/netdata/go/plugins/pkg/hostinfo"
	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

// RequestConfig is the configuration of the HTTP request.
// This structure is not intended to be used directly as part of a module's configuration.
// Supported configuration file formats: YAML.
type RequestConfig struct {
	// URL specifies the URL to access.
	URL string `yaml:"url" json:"url"`

	// Username specifies the username for basic HTTPConfig authentication.
	Username string `yaml:"username,omitempty" json:"username"`

	// Password specifies the password for basic HTTPConfig authentication.
	Password string `yaml:"password,omitempty" json:"password"`

	// BearerTokenFile specifies the path to a file containing a bearer token
	// to be used for HTTP authentication.
	// The token is read from the file and included in the Authorization header as "Bearer <token>".
	BearerTokenFile string `yaml:"bearer_token_file,omitempty" json:"bearer_token_file"`

	// Method specifies the HTTPConfig method (GET, POST, PUT, etc.). An empty string means GET.
	Method string `yaml:"method,omitempty" json:"method"`

	// Headers specifies the HTTP request header fields to be sent by the client.
	Headers map[string]string `yaml:"headers,omitempty" json:"headers"`

	// Body specifies the HTTP request body to be sent by the client.
	Body string `yaml:"body,omitempty" json:"body"`
}

// Copy makes a full copy of the RequestConfig.
func (r RequestConfig) Copy() RequestConfig {
	if r.Headers == nil {
		return r
	}

	headers := make(map[string]string, len(r.Headers))
	maps.Copy(headers, r.Headers)
	r.Headers = headers
	return r
}

// RedactedURL returns the URL for errors and log lines: without the password, or "<invalid URL>" if ParseURL refuses it.
func (r RequestConfig) RedactedURL() string {
	u, err := ParseURL(r.URL)
	if err != nil {
		return "<invalid URL>"
	}
	if u.User == nil {
		return r.URL
	}
	return u.Redacted()
}

var userAgent = fmt.Sprintf("Netdata %s.plugin/%s", executable.Name, buildinfo.Version)

// NewHTTPRequest builds a request, reading a configured bearer file with reduced
// authority on every call. Requests without a bearer file create no file reader.
func NewHTTPRequest(ctx context.Context, cfg RequestConfig) (*http.Request, error) {
	return newHTTPRequest(ctx, cfg, credentialfile.Read)
}

type readCredentialFile func(context.Context, string) ([]byte, error)

func newHTTPRequest(ctx context.Context, cfg RequestConfig, readFile readCredentialFile) (*http.Request, error) {
	if _, err := ParseURL(cfg.URL); err != nil {
		return nil, err
	}

	var body io.Reader
	if cfg.Body != "" {
		body = strings.NewReader(cfg.Body)
	}

	method := cfg.Method
	if method == "" {
		method = http.MethodGet
	}

	req, err := http.NewRequestWithContext(ctx, method, cfg.URL, body)
	if err != nil {
		return nil, err
	}

	req.Header.Set("User-Agent", userAgent)

	if err := setAuthentication(req, cfg, readFile); err != nil {
		return nil, err
	}

	for k, v := range cfg.Headers {
		switch strings.ToLower(k) {
		case "host":
			req.Host = v
		default:
			req.Header.Set(k, v)
		}
	}

	return req, nil
}

func setAuthentication(req *http.Request, cfg RequestConfig, readFile readCredentialFile) error {
	// Priority: Bearer Token > Basic Auth
	switch {
	case cfg.BearerTokenFile != "":
		return setBearerTokenAuth(req, cfg.BearerTokenFile, readFile)
	case cfg.Username != "" || cfg.Password != "":
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}
	return nil
}

func setBearerTokenAuth(req *http.Request, tokenFile string, readFile readCredentialFile) error {
	if readFile == nil {
		return fmt.Errorf("bearer token file reader unavailable: %w", safefile.ErrFile)
	}
	tokenBs, err := readFile(req.Context(), tokenFile)
	if err != nil {
		// A missing mounted service-account token is optional outside Kubernetes.
		if isOptionalK8sTokenFileError(tokenFile, hostinfo.IsInsideK8sCluster(), err) {
			return nil
		}
		return fmt.Errorf("bearer token file: %w", err)
	}

	token := strings.TrimSpace(string(tokenBs))
	if token == "" {
		return fmt.Errorf("bearer token file is empty")
	}

	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func isOptionalK8sTokenFileError(tokenFile string, insideK8s bool, err error) bool {
	return !insideK8s &&
		strings.HasPrefix(tokenFile, "/var/run/secrets/") &&
		errors.Is(err, fs.ErrNotExist)
}

// NewHTTPRequestWithPath appends a path to the base URL without changing cfg.
func NewHTTPRequestWithPath(ctx context.Context, cfg RequestConfig, urlPath string) (*http.Request, error) {
	return newHTTPRequestWithPath(ctx, cfg, urlPath, credentialfile.Read)
}

func newHTTPRequestWithPath(
	ctx context.Context,
	cfg RequestConfig,
	urlPath string,
	readFile readCredentialFile,
) (*http.Request, error) {
	// Joining the paths drops repeated slashes, which tell a mistyped URL from a valid one.
	if _, err := ParseURL(cfg.URL); err != nil {
		return nil, err
	}

	// Make a copy to avoid modifying the original config
	cfg = cfg.Copy()

	// Join the paths properly
	v, err := url.JoinPath(cfg.URL, urlPath)
	if err != nil {
		return nil, fmt.Errorf("failed to join URL path: %w", err)
	}
	cfg.URL = v

	return newHTTPRequest(ctx, cfg, readFile)
}

// errUnparseableURL stands for the parse error of a URL. The parse error repeats the URL, and its cause can quote a part
// of the user name or password. A mistyped URL can contain them without an "@", so no parse error is safe to show.
var errUnparseableURL = errors.New(
	"the URL cannot be parsed; check that it starts with a scheme such as 'http://', that the host and port are valid, " +
		"and that special characters in a user name or password are percent-encoded",
)

var errMistypedURL = errors.New(
	"the URL must start with 'http://' or 'https://', written once and followed by the host or 'user:password@host'",
)

// ParseURL parses a configured HTTP URL. It refuses a URL whose user name and password would appear in errors: one that
// cannot be parsed, and one in which net/url does not recognize them, so that neither net/http nor URL.Redacted hides the
// password. Its error never quotes the URL.
//
// It accepts what can also be a valid URL: a valid host with an "@" only in the path or query, which an unencoded "/" in
// the user name or password can produce, and any URL without an "@" that net/url can parse.
func ParseURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errUnparseableURL
	}
	if strings.Contains(rawURL, "@") && u.User == nil && (u.Host == "" || hasRepeatedScheme(u)) {
		return nil, errMistypedURL
	}
	return u, nil
}

// hasRepeatedScheme reports whether u was written as "http://http://host" or similar. The second scheme is then parsed
// as the host, with an empty port or followed by two slashes. A host can also be named "http".
func hasRepeatedScheme(u *url.URL) bool {
	name := u.Hostname()
	return (strings.EqualFold(name, "http") || strings.EqualFold(name, "https")) &&
		(strings.HasSuffix(u.Host, ":") || strings.HasPrefix(u.Path, "//"))
}

// URLQuery creates a URL-encoded query string from a single key-value pair.
func URLQuery(key, value string) string {
	return url.Values{key: []string{value}}.Encode()
}

// URLQueryMulti creates a URL-encoded query string from multiple key-value pairs.
func URLQueryMulti(params map[string]string) string {
	if len(params) == 0 {
		return ""
	}

	values := url.Values{}
	for k, v := range params {
		values.Set(k, v)
	}
	return values.Encode()
}
