// SPDX-License-Identifier: GPL-3.0-or-later

package oracledsn

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strings"

	goora "github.com/sijms/go-ora/v2"
)

// errInvalidDSN replaces the parse errors of the driver. They quote the whole DSN, or the server or option name, which
// hold a part of the password when its special characters are not percent-encoded.
var errInvalidDSN = errors.New("invalid oracle DSN: expected oracle://user:password@host:port/service[?option=value], " +
	"with special characters in the user name and password percent-encoded")

// Validate checks a DSN before the go-ora driver connects with it. Its error does not show the password. The driver does
// not show it either in the connection errors of a DSN that passes.
func Validate(dsn string) error {
	if isMisreadURL(dsn) {
		return errInvalidDSN
	}
	if _, err := goora.ParseConfig(dsn); err != nil {
		// A wallet file that cannot be read is also a parse error.
		if fileErr, ok := errors.AsType[*fs.PathError](err); ok && !strings.ContainsAny(fileErr.Path, "@=") {
			return fmt.Errorf("invalid oracle DSN: %w", fileErr)
		}
		return errInvalidDSN
	}
	return nil
}

// isMisreadURL reports whether the '@' that follows the password comes after the server part of the URL. A '/', '?' or
// '#' in the password ended that part too early, so the driver takes a part of the password for the server, and its
// connection errors print it.
func isMisreadURL(dsn string) bool {
	u, err := url.Parse(dsn)
	if err != nil {
		return true
	}
	if strings.Contains(u.EscapedPath()+u.EscapedFragment(), "@") {
		return true
	}
	// The driver refuses options it does not know, but ignores those it cannot decode.
	_, err = url.ParseQuery(u.RawQuery)
	return err != nil && strings.Contains(u.RawQuery, "@")
}
