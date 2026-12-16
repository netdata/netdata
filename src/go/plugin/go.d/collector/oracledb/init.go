// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/oracledsn"
)

func (c *Collector) validateDSN() error {
	if c.DSN == "" {
		return errors.New("invalid oracle DSN: dsn required but not set")
	}
	return oracledsn.Validate(c.DSN)
}
