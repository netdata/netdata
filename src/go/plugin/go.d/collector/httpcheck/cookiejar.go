// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

// TODO: support logging in with a username and password to get the cookie:
// https://community.netdata.cloud/t/howto-http-endpoint-collector-with-cookie-and-user-pass/3981

// refreshCookies loads the cookie file when its modification time changes.
func (c *Collector) refreshCookies(ctx context.Context) error {
	if c.CookieFile == "" {
		return nil
	}

	modTime, err := c.statCookieFile(ctx, c.CookieFile)
	if err != nil {
		return err
	}
	if c.cookieFileModTime.Equal(modTime) {
		return nil
	}

	c.Debugf("reading cookie file '%s'", c.CookieFile)
	jar, err := loadCookieJar(ctx, c.CookieFile, c.openCookieFile)
	if err != nil {
		return err
	}
	c.httpClient.Jar = jar
	c.cookieFileModTime = modTime

	return nil
}

// loadCookieJar reads a Netscape cookie file: https://everything.curl.dev/http/cookies/fileformat.html.
// Its errors name the line, never its content.
func loadCookieJar(
	ctx context.Context,
	path string,
	openFile func(context.Context, string) (io.ReadCloser, error),
) (http.CookieJar, error) {
	file, err := openFile(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	jar, err := cookiejar.New(&cookiejar.Options{
		PublicSuffixList: publicsuffix.List,
	})
	if err != nil {
		return nil, err
	}

	sc := bufio.NewScanner(file)
	for lineNumber := 1; sc.Scan(); lineNumber++ {
		line, httpOnly := strings.CutPrefix(strings.TrimSpace(sc.Text()), "#HttpOnly_")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		cookie, err := parseCookie(line)
		if err != nil {
			return nil, fmt.Errorf("cookie line %d: %w", lineNumber, err)
		}
		cookie.HttpOnly = httpOnly
		addCookie(jar, cookie)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read cookie file: %w", err)
	}

	return jar, nil
}

// parseCookie reads the fields domain, include-subdomains flag, path, secure flag, expiry, name
// and an optional value.
func parseCookie(line string) (*http.Cookie, error) {
	fields := strings.Fields(line)
	if len(fields) != 6 && len(fields) != 7 {
		return nil, fmt.Errorf("got %d fields, want 6 or 7", len(fields))
	}

	secure, err := strconv.ParseBool(fields[3])
	if err != nil {
		return nil, errors.New("invalid secure flag")
	}
	expires, err := strconv.ParseInt(fields[4], 10, 64)
	if err != nil {
		return nil, errors.New("invalid expiry")
	}

	cookie := &http.Cookie{
		Domain: fields[0],
		Path:   fields[2],
		Secure: secure,
		Name:   fields[5],
	}
	if expires > 0 {
		cookie.Expires = time.Unix(expires, 0)
	}
	if len(fields) == 7 {
		cookie.Value = fields[6]
	}
	return cookie, nil
}

func addCookie(jar http.CookieJar, cookie *http.Cookie) {
	cookieURL := &url.URL{
		Scheme: "http",
		Host:   cookie.Domain,
	}
	if cookie.Secure {
		cookieURL.Scheme = "https"
	}
	jar.SetCookies(cookieURL, append(jar.Cookies(cookieURL), cookie))
}
