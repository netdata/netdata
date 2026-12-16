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
	// An '@' here is the one that follows the password. A '/' or '#' in the password ended the server part of the URL too
	// early, so the driver takes a part of the password for the server, and its connection errors print it.
	if u, err := url.Parse(c.DSN); err != nil || strings.Contains(u.EscapedPath()+u.EscapedFragment(), "@") {
		return errInvalidDSN
	}
	return nil
}
