// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"errors"
	"net/url"

	goora "github.com/sijms/go-ora/v2"
)

// errInvalidURL replaces the error of url.Parse, which quotes the whole DSN, with the password.
var errInvalidURL = errors.New(
	"not a valid URL (special characters in the user name and password must be percent-encoded)",
)

func (c *Collector) validateDSN() error {
	if c.DSN == "" {
		return errors.New("dsn required but not set")
	}
	if _, err := goora.ParseConfig(c.DSN); err != nil {
		if _, ok := errors.AsType[*url.Error](err); ok {
			return errInvalidURL
		}
		return err
	}
	return nil
}
