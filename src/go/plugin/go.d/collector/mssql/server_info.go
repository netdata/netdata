// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
)

const (
	majorVersion2012 = 11
	majorVersion2016 = 13
	majorVersion2019 = 15
)

// serverInfo adds the properties as read, which tell when a connection reached another server.
type serverInfo struct {
	mssqlfunc.ServerInfo
	version       string
	engineEdition int
}

func newServerInfo(version string, edition int) *serverInfo {
	return &serverInfo{
		ServerInfo:    mssqlfunc.NewServerInfo(version, edition),
		version:       version,
		engineEdition: edition,
	}
}

func readServerInfo(ctx context.Context, db mssqlfunc.Queryer) (*serverInfo, error) {
	var version string
	var edition int
	if err := db.QueryRowContext(ctx, queryServerInfo).Scan(&version, &edition); err != nil {
		return nil, err
	}
	return newServerInfo(version, edition), nil
}

// Check and Functions can start before the first collection. A slow probe on a
// separate pool must not replace the version already observed by metrics.
func (c *Collector) ensureServerInfo(ctx context.Context, db mssqlfunc.Queryer) error {
	if c.serverInfo.Load() != nil {
		return nil
	}

	info, err := readServerInfo(ctx, db)
	if err != nil {
		return err
	}
	if c.serverInfo.CompareAndSwap(nil, info) {
		c.Debugf("connected to SQL Server version %s (major: %d, engine edition: %d)",
			info.version, info.MajorVersion, info.engineEdition)
	}
	return nil
}

// A pooled connection can reconnect to a different SQL Server version. Read
// the properties with the session counts before choosing the SQL that depends on them.
func (c *Collector) refreshServerInfo(version string, edition int) {
	if prev := c.serverInfo.Load(); prev != nil && prev.version == version && prev.engineEdition == edition {
		return
	}
	c.serverInfo.Store(newServerInfo(version, edition))
}

// currentServerInfo returns the server properties, or zero values before they are read.
func (c *Collector) currentServerInfo() serverInfo {
	if info := c.serverInfo.Load(); info != nil {
		return *info
	}
	return serverInfo{}
}

// SQL Server 2008 R2 (10.50) added the process CPU counters.
func (i serverInfo) hasProcessCPU() bool {
	if i.MajorVersion != 10 {
		return i.MajorVersion == 0 || i.MajorVersion > 10
	}
	_, rest, _ := strings.Cut(i.version, ".")
	minor, _, _ := strings.Cut(rest, ".")
	n, _ := strconv.Atoi(minor)
	return n >= 50
}
