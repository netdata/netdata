// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import "errors"

func (c *Collector) readUnits() ([]upsUnit, error) {
	if c.conn == nil {
		conn, err := c.establishConnection()
		if err != nil {
			return nil, err
		}
		c.conn = conn
	}

	units, err := c.conn.upsUnits()
	if err != nil {
		if !errors.Is(err, errUpsdCommand) {
			_ = c.conn.disconnect()
			c.conn = nil
		}
		return nil, err
	}
	c.Debugf("found %d UPS units", len(units))
	return units, nil
}

func (c *Collector) establishConnection() (upsdConn, error) {
	conn := c.newUpsdConn(c.Config)
	if err := conn.connect(); err != nil {
		return nil, err
	}
	if c.Username != "" && c.Password != "" {
		if err := conn.authenticate(c.Username, c.Password); err != nil {
			_ = conn.disconnect()
			return nil, err
		}
	}
	return conn, nil
}
