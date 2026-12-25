// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
)

const (
	engineEditionAzureSQLDatabase        = 5
	engineEditionAzureSQLManagedInstance = 8
)

const (
	majorVersion2012 = 11
	majorVersion2016 = 13
	majorVersion2019 = 15
)

type serverInfo struct {
	version       string
	majorVersion  int // zero when the version cannot be parsed
	engineEdition int
}

func newServerInfo(version string, edition int) *serverInfo {
	return &serverInfo{
		version:       version,
		majorVersion:  parseMajorVersion(version),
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
			info.version, info.majorVersion, info.engineEdition)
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

// forDiagnostics returns what selects the statements of Functions and the session history.
func (i serverInfo) forDiagnostics() mssqlfunc.ServerInfo {
	return mssqlfunc.ServerInfo{
		MajorVersion:            i.majorVersion,
		AzureSQLDatabase:        i.engineEdition == engineEditionAzureSQLDatabase,
		AzureSQLManagedInstance: i.engineEdition == engineEditionAzureSQLManagedInstance,
	}
}

// SQL Server 2008 R2 (10.50) added the process CPU counters.
func (i serverInfo) hasProcessCPU() bool {
	if i.majorVersion != 10 {
		return i.majorVersion == 0 || i.majorVersion > 10
	}
	_, rest, _ := strings.Cut(i.version, ".")
	minor, _, _ := strings.Cut(rest, ".")
	n, _ := strconv.Atoi(minor)
	return n >= 50
}

// parseMajorVersion extracts the major version from a string like "16.0.4175.1".
func parseMajorVersion(version string) int {
	major, _, _ := strings.Cut(version, ".")
	v, err := strconv.Atoi(major)
	if err != nil {
		return 0
	}
	return v
}
