// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"errors"
	"net/url"
	"strings"

	goora "github.com/sijms/go-ora/v2"
)

// errInvalidDSN replaces the parse errors of the driver. They quote the whole DSN, or the server or option name, which
// hold a part of the password when its special characters are not percent-encoded.
var errInvalidDSN = errors.New("expected oracle://user:password@host:port/service[?option=value], " +
	"with special characters in the user name and password percent-encoded")

func (c *Collector) validateDSN() error {
	if c.DSN == "" {
		return errors.New("dsn required but not set")
	}
	if _, err := goora.ParseConfig(c.DSN); err != nil {
		return errInvalidDSN
	}
	if isMisreadURL(c.DSN) {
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
