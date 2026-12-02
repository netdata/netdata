// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const (
	pgVersion94 = 9_04_00
	pgVersion10 = 10_00_00
	pgVersion11 = 11_00_00
	pgVersion13 = 13_00_00
	pgVersion14 = 14_00_00
	pgVersion17 = 17_00_00
)

func (c *Collector) collect() (map[string]int64, error) {
	if c.db == nil {
		db, err := c.openPrimaryConnection()
		if err != nil {
			return nil, err
		}
		c.db = db
		c.metricsDB.Store(db)
	}

	if c.pgVersion == 0 {
		ver, err := c.doQueryServerVersion()
		if err != nil {
			return nil, fmt.Errorf("querying server version error: %v", err)
		}
		c.pgVersion = ver
		c.Debugf("connected to PostgreSQL v%d", c.pgVersion)
	}

	if c.superUser == nil {
		v, err := c.doQueryIsSuperUser()
		if err != nil {
			return nil, fmt.Errorf("querying is super user error: %v", err)
		}
		c.superUser = &v
		c.Debugf("connected as super user: %v", *c.superUser)
	}

	if c.canExecutePgLsDir == nil && c.pgVersion >= pgVersion10 {
		v, err := c.doQueryCanExecutePgLsDir()
		if err != nil {
			return nil, fmt.Errorf("querying can execute pg_ls_dir() error: %v", err)
		}
		c.canExecutePgLsDir = &v
		c.Debugf("can execute pg_ls_dir(): %v", *c.canExecutePgLsDir)
	}

	if c.pgIsInRecovery == nil {
		v, err := c.doQueryPGIsInRecovery()
		if err != nil {
			return nil, fmt.Errorf("querying recovery status error: %v", err)
		}
		c.pgIsInRecovery = &v
		c.Debugf("the instance is in recovery mode: %v", *c.pgIsInRecovery)
	}

	now := time.Now()

	if now.Sub(c.recheckSettingsTime) > c.recheckSettingsEvery {
		c.recheckSettingsTime = now
		maxConn, err := c.doQuerySettingsMaxConnections()
		if err != nil {
			return nil, fmt.Errorf("querying settings max connections error: %v", err)
		}
		c.mx.maxConnections = maxConn

		maxLocks, err := c.doQuerySettingsMaxLocksHeld()
		if err != nil {
			return nil, fmt.Errorf("querying settings max locks held error: %v", err)
		}
		c.mx.maxLocksHeld = maxLocks
	}

	c.resetMetrics()

	if c.pgVersion >= pgVersion10 {
		// need 'backend_type' in pg_stat_activity
		c.addXactQueryRunningTimeChartsOnce.Do(func() {
			c.addTransactionsRunTimeHistogramChart()
			c.addQueriesRunTimeHistogramChart()
		})
	}
	if c.isSuperUser() {
		c.addWALFilesChartsOnce.Do(c.addWALFilesCharts)
	}

	if err := c.doQueryGlobalMetrics(); err != nil {
		return nil, err
	}
	if err := c.doQueryReplicationMetrics(); err != nil {
		return nil, err
	}
	if err := c.doQueryDatabasesMetrics(); err != nil {
		return nil, err
	}
	if c.dbSr != nil {
		if err := c.doQueryQueryableDatabases(); err != nil {
			return nil, err
		}
	}
	c.refreshRelations(now)
	if err := c.doQueryTablesMetrics(); err != nil {
		return nil, err
	}
	if err := c.doQueryIndexesMetrics(); err != nil {
		return nil, err
	}

	if now.Sub(c.doSlowTime) > c.doSlowEvery {
		c.doSlowTime = now
		if err := c.doQueryBloat(); err != nil {
			return nil, err
		}
		if err := c.doQueryColumns(); err != nil {
			return nil, err
		}
	}

	mx := make(map[string]int64)
	c.collectMetrics(mx)

	return mx, nil
}

func (c *Collector) openPrimaryConnection() (*sql.DB, error) {
	db, err := c.newConnectionPool()
	if err != nil {
		return nil, err
	}
	if err := c.ping(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error on pinging the Postgres database: %v", err)
	}
	return db, nil
}

// newConnectionPool configures a single-connection pool for the DSN database without dialing.
// Metrics ping it under the metrics timeout; Functions connect under their request contexts.
func (c *Collector) newConnectionPool() (*sql.DB, error) {
	if c.CloudAuth.IsEnabled() {
		cfg, err := pgx.ParseConfig(c.DSN)
		if err != nil {
			return nil, fmt.Errorf("error on parsing DSN: %v", err)
		}
		connector, err := c.azureADConnector(cfg, "Postgres database")
		if err != nil {
			return nil, err
		}
		return c.newDSNPool(connector), nil
	}

	connector, err := dsnConnector(c.DSN)
	if err != nil {
		return nil, fmt.Errorf("error on opening a connection with the Postgres database: %v", err)
	}
	return c.newDSNPool(connector), nil
}

// newDSNPool opens a pool for the DSN database, which both metrics and Functions connect to. It reports the
// connections the server refuses because of a connection limit (shareMetricsConnAfterRefusal): a Function session
// can be what took the slot.
func (c *Collector) newDSNPool(connector driver.Connector) *sql.DB {
	return newPool(refusalObserver{Connector: connector, refused: c.shareMetricsConnAfterRefusal})
}

func (c *Collector) openSecondaryConnection(dbname string) (*sql.DB, string, error) {
	cfg, err := pgx.ParseConfig(c.DSN)
	if err != nil {
		return nil, "", fmt.Errorf("error on parsing DSN: %v", err)
	}

	cfg.Database = dbname

	if c.CloudAuth.IsEnabled() {
		target := fmt.Sprintf("secondary Postgres database [%s]", dbname)
		connector, err := c.azureADConnector(cfg, target)
		if err != nil {
			return nil, "", err
		}
		db := newPool(connector)
		if err := c.ping(db); err != nil {
			_ = db.Close()
			return nil, "", fmt.Errorf("error on pinging the %s: %w", target, err)
		}
		return db, "", nil
	}

	connStr := stdlib.RegisterConnConfig(cfg)

	connector, err := dsnConnector(connStr)
	if err != nil {
		stdlib.UnregisterConnConfig(connStr)
		return nil, "", fmt.Errorf("error on opening a secondary connection with the Postgres database [%s]: %v", dbname, err)
	}
	db := newPool(connector)

	if err := c.ping(db); err != nil {
		stdlib.UnregisterConnConfig(connStr)
		_ = db.Close()
		return nil, "", fmt.Errorf("error on pinging the secondary Postgres database [%s]: %w", dbname, err)
	}

	return db, connStr, nil
}

// dsnConnector returns a connector for a DSN or a registered connection config, without dialing.
func dsnConnector(dsn string) (driver.Connector, error) {
	return stdlib.GetDefaultDriver().(driver.DriverContext).OpenConnector(dsn)
}

// azureADConnector returns a connector that authenticates with an Azure AD token, without dialing.
func (c *Collector) azureADConnector(cfg *pgx.ConnConfig, target string) (driver.Connector, error) {
	if c.azureTokenProvider == nil {
		return nil, fmt.Errorf("cloud auth token provider is not initialized for %s", target)
	}
	return stdlib.GetConnector(*cfg, stdlib.OptionBeforeConnect(c.azureADBeforeConnect)), nil
}

func (c *Collector) ping(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout.Duration())
	defer cancel()
	return db.PingContext(ctx)
}

// connMaxLifetime is the age at which a pool closes a connection and opens a new one on next use.
const connMaxLifetime = 10 * time.Minute

// newPool opens a single-connection pool over connector, without dialing.
func newPool(connector driver.Connector) *sql.DB {
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(connMaxLifetime)
	return db
}

func (c *Collector) azureADBeforeConnect(ctx context.Context, cfg *pgx.ConnConfig) error {
	token, _, err := c.azureTokenProvider.Token(ctx)
	if err != nil {
		return err
	}
	cfg.Password = token
	return nil
}

func (c *Collector) isSuperUser() bool { return c.superUser != nil && *c.superUser }

func (c *Collector) canQueryReplicationSlotFiles() bool {
	return c.isSuperUser() || (c.canExecutePgLsDir != nil && *c.canExecutePgLsDir)
}

func (c *Collector) isPGInRecovery() bool { return c.pgIsInRecovery != nil && *c.pgIsInRecovery }

func (c *Collector) getDBMetrics(name string) *dbMetrics {
	db, ok := c.mx.dbs[name]
	if !ok {
		db = &dbMetrics{name: name}
		c.mx.dbs[name] = db
	}
	return db
}

func (c *Collector) getReplAppMetrics(name string) *replStandbyAppMetrics {
	app, ok := c.mx.replApps[name]
	if !ok {
		app = &replStandbyAppMetrics{name: name}
		c.mx.replApps[name] = app
	}
	return app
}

func (c *Collector) getReplSlotMetrics(name string) *replSlotMetrics {
	slot, ok := c.mx.replSlots[name]
	if !ok {
		slot = &replSlotMetrics{name: name}
		c.mx.replSlots[name] = slot
	}
	return slot
}

func parseInt(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

func parseFloat(s string) int64 {
	v, _ := strconv.ParseFloat(s, 64)
	return int64(v)
}

//go:fix inline
func newInt(v int64) *int64 {
	return new(v)
}

func calcPercentage(value, total int64) (v int64) {
	if total == 0 {
		return 0
	}
	if v = value * 100 / total; v < 0 {
		v = -v
	}
	return v
}

func calcDeltaPercentage(a, b incDelta) int64 {
	return calcPercentage(a.delta(), a.delta()+b.delta())
}

func removeSpaces(s string) string {
	return reSpace.ReplaceAllString(s, "_")
}

var reSpace = regexp.MustCompile(`\s+`)
