// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadCookieJar_SeveralCookiesOfOneDomain(t *testing.T) {
	files := &cookieFile{
		content: `# Netscape HTTP Cookie File
example.com	FALSE	/	FALSE	0	first	1
example.com	FALSE	/	TRUE	0	second	2
#HttpOnly_example.com	FALSE	/app	FALSE	0	third	3
example.com	FALSE	/	FALSE	1	expired	4
example.com	FALSE	/	TRUE	0	empty
`,
	}
	tests := map[string][]string{
		"http://example.com":          {"first=1"},
		"http://www.example.com":      {"first=1"},
		"https://example.com":         {"first=1", "second=2", "empty="},
		"http://example.com/app/main": {"third=3", "first=1"},
		"http://example.org":          nil,
	}

	jar, err := loadCookieJar(t.Context(), "cookies", files.Open)
	require.NoError(t, err)

	for rawURL, want := range tests {
		t.Run(rawURL, func(t *testing.T) {
			assert.Equal(t, want, cookiesFor(t, jar, rawURL))
		})
	}
}

func TestLoadCookieJar_Malformed(t *testing.T) {
	const secret = "private-cookie-sentinel"
	tests := map[string]string{
		"field count":        secret,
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
