// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplateYAML string

// Creator registers the mssql collector. Jobs write session history to history if their options turn it on.
func Creator(history *SessionHistory) collectorapi.Creator {
	if history == nil {
		panic("mssql Creator requires a non-nil session history")
	}
	return collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 {
			c := New()
			c.sessionHistory = history
			return c
		},
		Config:          func() any { return &Config{} },
		SharedFunctions: mssqlfunc.Methods,
		AgentFunctions:  func() []funcapi.FunctionConfig { return mssqlfunc.HistoryMethods(history.Available) },
		MethodHandler: func(job collectorapi.RuntimeJob) funcapi.MethodHandler {
			if job == nil { // Agent Functions run without a job.
				return mssqlfunc.NewHistoryHandler(history)
			}
			return mssqlFunctionHandler(job)
		},
	}
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	c := &Collector{
		Config:  defaultConfig(),
		store:   store,
		metrics: newMetrics(store),
	}
	c.parts = c.newParts()
	return c
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics *metrics
	parts   []part // in the order of the next cycle

	// Metrics, Functions and the reads of live sessions use separate single-connection pools,
	// so a slow diagnostic query delays neither metric collection nor Running Queries. db
	// connects on the first check or poll; the others are created in Init, connect on their
	// first request and are never replaced by one.
	db         *sql.DB
	functionDB *sql.DB
	sessionDB  *sql.DB

	conn *metricsConn // the connection of db that the current check or cycle uses

	serverInfo atomic.Pointer[serverInfo]

	hadrEnabled bool // Always On availability groups are enabled on the instance

	// databaseIO, backups and the databases come from earlier collections of the server that started at serverStart.
	serverStart   time.Time
	databaseIO    map[string]*databaseIO
	cyclesSinceIO int // cycles since databaseIO was read
	backups       backupHistory
	cpuBase       cpuBaseline

	// userDatabases are the names of the user databases, including offline ones. onlineDatabases are the databases with
	// charts that are online. Both keep the last known list while the database status cannot be read.
	userDatabases   map[string]bool
	onlineDatabases []string

	// currentLocksRetryAt ends the pause after a count of the current locks that took too long.
	currentLocksRetryAt time.Time

	// agentJobs are the SQL Server Agent jobs that have charts, by job ID.
	agentJobs map[string]agentJob

	funcRouter funcapi.MethodHandler

	// sessionHistory is nil in tests that construct the collector directly.
	sessionHistory *SessionHistory
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return err
	}

	functionDB, err := c.newConnectionPool()
	if err != nil {
		return err
	}
	c.functionDB = functionDB
	sessionDB, err := c.newConnectionPool()
	if err != nil {
		return err
	}
	c.sessionDB = sessionDB
	c.funcRouter = mssqlfunc.NewRouter(functionDeps{
		collector: c,
	}, c.Logger, c.Functions)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	if err := c.connect(ctx); err != nil {
		return err
	}
	defer c.disconnect()

	probeCtx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	err := c.ensureServerInfo(probeCtx, c.conn)
	cancel()
	if err != nil {
		return fmt.Errorf("failed to query version: %w", err)
	}
	return c.checkRequiredViews(ctx)
}

func (c *Collector) Collect(ctx context.Context) error { return c.collect(ctx) }

// Run samples what the sessions do when the job keeps a session history.
func (c *Collector) Run(ctx context.Context, ready func()) error {
	ready()
	if c.Functions.SessionHistory.Enabled && c.sessionHistory != nil {
		c.recordSessions(ctx)
	}
	<-ctx.Done() // returning earlier would fail the job
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
	// The Function pools stay set after Close so an in-flight request fails with a closed-database
	// error instead of a nil dereference; sql.DB.Close tolerates a repeated Cleanup.
	for _, db := range []*sql.DB{c.functionDB, c.sessionDB} {
		if db == nil {
			continue
		}
		if err := db.Close(); err != nil {
			c.Errorf("cleanup: error closing Function database connection: %v", err)
		}
	}
	if c.db != nil {
		if err := c.db.Close(); err != nil {
			c.Errorf("cleanup: error closing database connection: %v", err)
		}
		c.db = nil
	}
}
