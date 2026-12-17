// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

func (c *Collector) collect(ctx context.Context, check bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := c.getConnection(ctx)
	if err != nil {
		return err
	}
	unitCount, err := c.collectUnits(ctx, conn, check)
	if err != nil {
		c.closeConnection()
		return err
	}

	var fileErr error
	if c.CollectUnitFiles && len(c.IncludeUnitFiles) > 0 && c.systemdVersion >= 230 {
		if fileErr = c.refreshUnitFiles(ctx, conn); fileErr != nil {
			c.closeConnection()
			// An empty list after a populated poll must reach the chart engine
			// so it can retire the last unit even when the file query fails.
			if check || ctx.Err() != nil || (unitCount == 0 && !c.hadUnits) {
				return fileErr
			}
			c.Limit("systemdunits:list-unit-files", 1, time.Hour).Warning(fileErr)
		}
	}

	if check {
		if unitCount == 0 && len(c.cachedUnitFiles) == 0 {
			return errors.New("no metrics collected")
		}
		return nil
	}
	c.hadUnits = unitCount > 0
	for _, file := range c.cachedUnitFiles {
		c.metrics.writeUnitFile(file, fileErr == nil)
	}
	return nil
}

func (c *Collector) getConnection(ctx context.Context) (systemdConnection, error) {
	if c.conn == nil {
		conn, err := c.client.connect()
		if err != nil {
			return nil, fmt.Errorf("error on creating a connection: %w", err)
		}
		c.conn = conn
	}
	if c.systemdVersion == 0 {
		ver, err := c.getSystemdVersion(ctx, c.conn)
		if err != nil {
			c.closeConnection()
			return nil, err
		}
		c.systemdVersion = ver
	}
	return c.conn, nil
}

func (c *Collector) closeConnection() {
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}

var reVersion = regexp.MustCompile(`[0-9][0-9][0-9]`)

const versionProperty = "Version"

func (c *Collector) getSystemdVersion(ctx context.Context, conn systemdConnection) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	c.Debugf("calling function 'GetManagerProperty'")
	version, err := conn.GetManagerPropertyContext(ctx, versionProperty)
	if err != nil {
		return 0, fmt.Errorf("error on getting '%s' manager property: %w", versionProperty, err)
	}

	c.Debugf("systemd version: %s", version)

	major := reVersion.FindString(version)
	if major == "" {
		return 0, fmt.Errorf("couldn't parse systemd version string '%s'", version)
	}

	ver, err := strconv.Atoi(major)
	if err != nil {
		return 0, fmt.Errorf("couldn't parse systemd version string '%s': %v", version, err)
	}

	return ver, nil
}
