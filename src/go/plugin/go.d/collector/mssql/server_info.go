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
	majorVersion2016 = 13
	majorVersion2019 = 15
)

type serverInfo struct {
	version       string
	majorVersion  int // zero when the version cannot be parsed
	engineEdition int
}

// ensureServerInfo reads the server properties through db unless they are already known.
// Metrics and Functions share them. Both may query before either stores the result, which
// is harmless because they read the same instance.
func (c *Collector) ensureServerInfo(ctx context.Context, db mssqlfunc.Queryer) error {
	if c.serverInfo.Load() != nil {
		return nil
	}

	var info serverInfo
	if err := db.QueryRowContext(ctx, queryServerInfo).Scan(&info.version, &info.engineEdition); err != nil {
		return err
	}
	info.majorVersion = parseMajorVersion(info.version)
	c.serverInfo.Store(&info)

	c.Debugf("connected to SQL Server version %s (major: %d, engine edition: %d)",
		info.version, info.majorVersion, info.engineEdition)
	return nil
}

// currentServerInfo returns the server properties, or zero values before they are read.
func (c *Collector) currentServerInfo() serverInfo {
	if info := c.serverInfo.Load(); info != nil {
		return *info
	}
	return serverInfo{}
}

// forDiagnostics returns what selects the statements that metrics and Functions share.
func (i serverInfo) forDiagnostics() mssqlfunc.ServerInfo {
	return mssqlfunc.ServerInfo{
		MajorVersion:            i.majorVersion,
		AzureSQLDatabase:        i.engineEdition == engineEditionAzureSQLDatabase,
		AzureSQLManagedInstance: i.engineEdition == engineEditionAzureSQLManagedInstance,
	}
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
