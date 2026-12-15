// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

func (c *Collector) ensureConnection(ctx context.Context) error {
	if c.db == nil {
		db, err := c.openConnection(ctx)
		if err != nil {
			return err
		}
		c.db = db
	}

	if _, _, _, loaded := c.serverProperties(); !loaded {
		version, engineEdition, err := c.queryVersion(ctx)
		if err != nil {
			return fmt.Errorf("failed to query version: %w", err)
		}
		c.setServerProperties(version, engineEdition)
		c.Debugf(
			"connected to SQL Server version %s (major: %d, engine edition: %d)",
			version,
			c.currentMajorVersion(),
			engineEdition,
		)
	}

	return nil
}

// A missing scalar counter aborts collection even if other performance counters are readable.
// Check those rows and access to required views without polling optional stores like msdb.
func (c *Collector) checkMetrics(ctx context.Context) error {
	if _, err := c.readCounter(ctx, queryBatchRequests, "batch requests"); err != nil {
		return err
	}
	if _, err := c.readCounter(ctx, querySQLErrors, "sql errors"); err != nil {
		return err
	}
	if _, err := c.readCounter(ctx, queryAccessMethods, "access methods"); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	if _, err := c.db.ExecContext(ctx, queryCheckInstanceViews); err != nil {
		return fmt.Errorf("instance views check failed: %w", err)
	}
	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	if err := c.ensureConnection(ctx); err != nil {
		return err
	}
	if !c.hadrChecked {
		if err := c.checkHadrEnabled(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.Debugf("HADR check failed: %v", err)
		}
		c.hadrChecked = true
	}

	if err := c.collectInstanceMetrics(ctx); err != nil {
		return err
	}
	if err := c.collectDatabaseMetrics(ctx); err != nil {
		return err
	}
	if err := c.collectLockMetrics(ctx); err != nil {
		return err
	}
	if err := c.collectWaitStats(ctx); err != nil {
		return err
	}
	jobs := c.collectJobStatus(ctx)
	if err := c.collectReplicationStatus(ctx); err != nil {
		return err
	}
	if c.hadrEnabled {
		if err := c.collectAvailabilityGroups(ctx); err != nil {
			c.Limit("mssql:ag-metrics", 1, time.Hour).Warningf("AG metrics collection failed: %v", err)
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	c.jobs = jobs
	return nil
}

func (c *Collector) openConnection(ctx context.Context) (*sql.DB, error) {
	db, err := c.newConnectionPool()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error pinging database: %w", err)
	}

	return db, nil
}

// newConnectionPool configures a single-connection pool without dialing. Metrics ping it
// under the metrics timeout; Functions connect lazily under their own request contexts.
func (c *Collector) newConnectionPool() (*sql.DB, error) {
	driverName, dsn, err := c.resolveConnectionParams()
	if err != nil {
		return nil, err
	}

	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("error opening connection: %v", err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(10 * time.Minute)

	return db, nil
}

func (c *Collector) resolveConnectionParams() (string, string, error) {
	driverName := sqladapter.MSSQLDriver(c.CloudAuth)
	dsn := c.DSN
	if c.CloudAuth.IsEnabled() {
		var err error
		dsn, err = sqladapter.BuildMSSQLAzureADDSN(c.DSN, c.CloudAuth)
		if err != nil {
			return "", "", fmt.Errorf("error preparing cloud auth SQL Server DSN: %v", err)
		}
	}
	return driverName, dsn, nil
}

func (c *Collector) queryVersion(ctx context.Context) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	return queryServerProperties(ctx, c.db)
}

// parseMajorVersion extracts the major version from a string like "16.0.4175.1"
func parseMajorVersion(version string) int {
	major, _, _ := strings.Cut(version, ".")
	v, err := strconv.Atoi(major)
	if err != nil {
		return 0
	}
	return v
}
