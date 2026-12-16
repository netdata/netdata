// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadCookieJar_SentCookies(t *testing.T) {
	tests := map[string]struct {
		content string
		want    map[string][]string // by request URL
	}{
		"with subdomains": {
			content: `
example.com TRUE / FALSE 0 first 1
example.com TRUE / FALSE 0 second 2`,
			want: map[string][]string{
				"http://example.com":         {"first=1", "second=2"},
				"http://www.example.com":     {"first=1", "second=2"},
				"http://api.www.example.com": {"first=1", "second=2"},
				"http://notexample.com":      nil,
			},
		},
		"exact host only": {
			content: `
example.com FALSE / FALSE 0 first 1
example.com FALSE / FALSE 0 second 2`,
			want: map[string][]string{
				"http://example.com":     {"first=1", "second=2"},
				"http://www.example.com": nil,
			},
		},
		"both subdomain flags": {
			content: `
example.com TRUE / FALSE 0 shared 1
example.com FALSE / FALSE 0 exact 2
www.example.com FALSE / FALSE 0 www 3`,
			want: map[string][]string{
				"http://example.com":     {"shared=1", "exact=2"},
				"http://www.example.com": {"shared=1", "www=3"},
				"http://api.example.com": {"shared=1"},
			},
		},
		// The flag decides, not the dot.
		"leading dot": {
			content: `
.example.com TRUE / FALSE 0 shared 1
.example.com FALSE / FALSE 0 exact 2`,
			want: map[string][]string{
				"http://example.com":     {"shared=1", "exact=2"},
				"http://www.example.com": {"shared=1"},
			},
		},
		"IP address": {
			content: `
192.0.2.1 TRUE / FALSE 0 first 1
192.0.2.1 FALSE / FALSE 0 second 2`,
			want: map[string][]string{
				"http://192.0.2.1:8080": {"first=1", "second=2"},
				"http://192.0.2.2:8080": nil,
			},
		},
		"secure": {
			content: `
example.com TRUE / TRUE 0 secure 1
example.com TRUE / TRUE 0 secure2 2
example.com TRUE / FALSE 0 plain 3`,
			want: map[string][]string{
				"http://example.com":      {"plain=3"},
				"http://www.example.com":  {"plain=3"},
				"https://example.com":     {"secure=1", "secure2=2", "plain=3"},
				"https://www.example.com": {"secure=1", "secure2=2", "plain=3"},
			},
		},
		"path": {
			content: `
example.com TRUE /app FALSE 0 app 1
example.com TRUE / FALSE 0 root 2`,
			want: map[string][]string{
				"http://www.example.com/":          {"root=2"},
				"http://www.example.com/app/login": {"app=1", "root=2"},
			},
		},
		"HttpOnly": {
			content: `
#HttpOnly_.example.com TRUE / FALSE 0 shared 1
#HttpOnly_example.com FALSE / FALSE 0 exact 2
# HttpOnly_example.com TRUE / FALSE 0 comment 3`,
			want: map[string][]string{
				"http://example.com":     {"shared=1", "exact=2"},
				"http://www.example.com": {"shared=1"},
			},
		},
		"no value": {
			content: `
example.com TRUE / FALSE 0 empty
example.com TRUE / FALSE 0 last 1`,
			want: map[string][]string{
				"http://www.example.com": {"empty=", "last=1"},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			files := &cookieFile{
				content: test.content,
			}

			jar, err := loadCookieJar(t.Context(), "cookies", files.Open)

			require.NoError(t, err)
			got := make(map[string][]string)
			for rawURL := range test.want {
				got[rawURL] = cookiesFor(t, jar, rawURL)
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestLoadCookieJar_Expiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiresIn := func(d time.Duration) int64 { return time.Now().Add(d).Unix() }
		files := &cookieFile{
			content: fmt.Sprintf(`
example.com TRUE / FALSE %d expired 1
example.com TRUE / FALSE %d hour 2
example.com TRUE / FALSE %d day 3
example.com TRUE / FALSE 0 session 4`,
				expiresIn(-time.Hour), expiresIn(time.Hour), expiresIn(24*time.Hour)),
		}

		jar, err := loadCookieJar(t.Context(), "cookies", files.Open)

		require.NoError(t, err)
		assert.Equal(t, []string{"hour=2", "day=3", "session=4"}, cookiesFor(t, jar, "http://example.com"))
		time.Sleep(2 * time.Hour)
		assert.Equal(t, []string{"day=3", "session=4"}, cookiesFor(t, jar, "http://example.com"))
	})
}

func TestLoadCookieJar_Malformed(t *testing.T) {
	const secret = "private-cookie-sentinel"
	tests := map[string]string{
		"field count":        secret,
		"subdomain flag":     ".example.com " + secret + " / FALSE 0 session value",
		"secure flag":        ".example.com TRUE / " + secret + " 0 session value",
		"expiry":             ".example.com TRUE / FALSE " + secret + " session value",
		"scanner line limit": strings.Repeat(secret, 5000),
	}

	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			files := &cookieFile{
				content: content,
			}

			jar, err := loadCookieJar(t.Context(), "cookies", files.Open)

			require.Error(t, err)
			assert.Nil(t, jar)
			assert.NotContains(t, err.Error(), secret)
		})
	}
}

func TestLoadCookieJar_ReadError(t *testing.T) {
	failure := errors.New("synthetic read failure")
	files := &cookieFile{
		content: ".example.com TRUE / FALSE 0 session value\n",
		readErr: failure,
	}

	jar, err := loadCookieJar(t.Context(), "cookies", files.Open)

	require.ErrorIs(t, err, failure)
	assert.Nil(t, jar, "the cookies before the failure are not enough")
	assert.Equal(t, 1, files.closes)
}

func TestLoadCookieJar_NoTotalSizeLimit(t *testing.T) {
	files := &cookieFile{
		content: strings.Repeat("# comment\n", 120000) + ".example.com TRUE / FALSE 0 session value\n",
	}

	jar, err := loadCookieJar(t.Context(), "cookies", files.Open)

	require.NoError(t, err)
	assert.Equal(t, []string{"session=value"}, cookiesFor(t, jar, "http://www.example.com"))
}

func TestCollector_RefreshCookies(t *testing.T) {
	files := &cookieFile{
		content: ".example.com TRUE / FALSE 0 session first\n",
		modTime: time.Unix(100, 0),
	}
	c := New()
	c.CookieFile = "cookies"
	c.httpClient = &http.Client{}
	c.statCookieFile = files.Stat
	c.openCookieFile = files.Open
	loaded := func() []string { return cookiesFor(t, c.httpClient.Jar, "http://www.example.com") }

	require.NoError(t, c.refreshCookies(t.Context()))
	assert.Equal(t, []string{"session=first"}, loaded())
	assert.Equal(t, []context.Context{t.Context(), t.Context()}, files.contexts)

	files.content = ".example.com TRUE / FALSE 0 session second\n"
	require.NoError(t, c.refreshCookies(t.Context()))
	assert.Equal(t, []string{"session=first"}, loaded(), "the modification time is the same")

	files.modTime = time.Unix(101, 0)
	require.NoError(t, c.refreshCookies(t.Context()))
	assert.Equal(t, []string{"session=second"}, loaded())

	files.content = "invalid"
	files.modTime = time.Unix(102, 0)
	require.Error(t, c.refreshCookies(t.Context()))
	require.Error(t, c.refreshCookies(t.Context()), "a file that failed to load is read again")

	assert.Equal(t, 4, files.opens)
	assert.Equal(t, files.opens, files.closes)
}

func TestCollector_RefreshCookies_FileErrors(t *testing.T) {
	failure := errors.New("synthetic file failure")
	tests := map[string]*cookieFile{
		"stat": {statErr: failure},
		"open": {openErr: failure},
	}

	for name, files := range tests {
		t.Run(name, func(t *testing.T) {
			files.modTime = time.Unix(100, 0)
			c := New()
			c.CookieFile = "cookies"
			c.statCookieFile = files.Stat
			c.openCookieFile = files.Open

			require.ErrorIs(t, c.refreshCookies(t.Context()), failure)
			assert.Zero(t, files.closes)
		})
	}
}

// The job checks example.com, which redirects to a subdomain that requires both cookies.
func TestCollector_CookiesAfterRedirectToSubdomain(t *testing.T) {
	const both = "first=1; second=2"
	tests := map[string]struct {
		content    string
		wantSent   map[string]string // Cookie header by host
		wantStatus string
	}{
		"with subdomains": {
			content: `
example.com TRUE / FALSE 0 first 1
example.com TRUE / FALSE 0 second 2`,
			wantSent: map[string]string{
				"example.com":     both,
				"app.example.com": both,
			},
			wantStatus: statusSuccess,
		},
		"exact host only": {
			content: `
example.com FALSE / FALSE 0 first 1
example.com FALSE / FALSE 0 second 2`,
			wantSent: map[string]string{
				"example.com":     both,
				"app.example.com": "",
			},
			wantStatus: statusBadStatus,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			sent := make(map[string]string)
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				cookies := r.Header.Get("Cookie")
				mu.Lock()
				sent[r.Host] = cookies
				mu.Unlock()
				if r.Host == "example.com" {
					http.Redirect(w, r, "http://app.example.com/", http.StatusFound)
				} else if cookies != both {
					w.WriteHeader(http.StatusUnauthorized)
				}
			})
			addr := strings.TrimPrefix(c.URL, "http://")
			files := &cookieFile{
				content: test.content,
				modTime: time.Unix(1, 0),
			}
			c.URL = "http://example.com/"
			c.CookieFile = "cookies"
			c.statCookieFile = files.Stat
			c.openCookieFile = files.Open
			require.NoError(t, c.Init(t.Context()))
			c.httpClient.Transport = &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return new(net.Dialer).DialContext(ctx, network, addr)
				},
			}

			require.NoError(t, collectCycle(t, t.Context(), c))

			assert.Equal(t, test.wantStatus, readSample(t, c).status)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, test.wantSent, sent)
		})
	}
}

// cookieFile is an in-memory file that records how it is used.
type cookieFile struct {
	content string
	modTime time.Time

	statErr error
	openErr error
	readErr error // returned after the content

	contexts []context.Context // of every call
	opens    int
	closes   int
}

func (f *cookieFile) Stat(ctx context.Context, _ string) (time.Time, error) {
	f.contexts = append(f.contexts, ctx)
	return f.modTime, f.statErr
}

func (f *cookieFile) Open(ctx context.Context, _ string) (io.ReadCloser, error) {
	f.contexts = append(f.contexts, ctx)
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.opens++
	var r io.Reader = strings.NewReader(f.content)
	if f.readErr != nil {
		r = io.MultiReader(r, iotest.ErrReader(f.readErr))
	}
	return &cookieFileReader{
		Reader: r,
		file:   f,
	}, nil
}

type cookieFileReader struct {
	io.Reader
	file *cookieFile
}

func (r *cookieFileReader) Close() error {
	r.file.closes++
	return nil
}

func cookiesFor(t *testing.T, jar http.CookieJar, rawURL string) []string {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	var cookies []string
	for _, cookie := range jar.Cookies(u) {
		cookies = append(cookies, cookie.String())
	}
	return cookies
}
