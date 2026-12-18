// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"fmt"
	"regexp"
	"strconv"

	"github.com/coreos/go-systemd/v22/dbus"
)

// patternQueriesVersion is the first systemd version that can list units and unit files by pattern.
// See https://github.com/systemd/systemd/pull/3142.
const patternQueriesVersion = 230

// systemdConn is the part of the systemd D-Bus connection that the collector uses.
type systemdConn interface {
	Close()
	GetManagerPropertyContext(ctx context.Context, prop string) (string, error)
	GetUnitPropertyContext(ctx context.Context, unit, prop string) (*dbus.Property, error)
	ListUnitsContext(ctx context.Context) ([]dbus.UnitStatus, error)
	ListUnitsByPatternsContext(ctx context.Context, states, patterns []string) ([]dbus.UnitStatus, error)
	ListUnitFilesByPatternsContext(ctx context.Context, states, patterns []string) ([]dbus.UnitFile, error)
}

func connectToSystemd() (systemdConn, error) {
	// The connection is closed when its context is done, and it has to outlive a single collection.
	return dbus.NewWithContext(context.Background())
}

// openConnection returns the current connection to systemd, or a new one if there is none.
func (c *Collector) openConnection(ctx context.Context) (systemdConn, error) {
	if c.conn == nil {
		conn, err := c.connect()
		if err != nil {
			return nil, fmt.Errorf("connect to systemd: %w", err)
		}
		c.conn = conn
	}
	if c.systemdVersion == 0 {
		version, err := c.querySystemdVersion(ctx, c.conn)
		if err != nil {
			c.closeConnection()
			return nil, fmt.Errorf("get systemd version: %w", err)
		}
		c.Debugf("systemd version: %d", version)
		c.systemdVersion = version
	}
	return c.conn, nil
}

func (c *Collector) closeConnection() {
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}

func (c *Collector) querySystemdVersion(ctx context.Context, conn systemdConn) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	version, err := conn.GetManagerPropertyContext(ctx, "Version")
	if err != nil {
		return 0, err
	}
	return parseSystemdVersion(version)
}

var reSystemdVersion = regexp.MustCompile(`[0-9]{3}`)

// parseSystemdVersion returns the major version: 257 for "257.13-1~deb13u1".
func parseSystemdVersion(version string) (int, error) {
	major := reSystemdVersion.FindString(version)
	if major == "" {
		return 0, fmt.Errorf("unexpected version format: %s", version)
	}
	return strconv.Atoi(major)
}
