// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("postgres", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: pgfunc.Methods,
		MethodHandler:   pgFunctionHandler,
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config: Config{
			Timeout:            confopt.Duration(time.Second * 2),
			DSN:                "postgres://postgres:postgres@127.0.0.1:5432/postgres",
			XactTimeHistogram:  []float64{.1, .5, 1, 2.5, 5, 10},
			QueryTimeHistogram: []float64{.1, .5, 1, 2.5, 5, 10},
			// charts: 20 x table, 4 x index.
			// https://discord.com/channels/847502280503590932/1022693928874549368
			MaxDBTables:  50,
			MaxDBIndexes: 250,
			Functions: pgfunc.FunctionsConfig{
				TopQueries: pgfunc.TopQueriesConfig{
					Limit: 500,
				},
			},
		},
		store:            store,
		meter:            meter,
		srvInst:          newServerInstruments(meter),
		functionConnTurn: make(chan struct{}, 1),
		dbConns:          make(map[string]*dbConn),
		mx: &pgMetrics{
			dbs:       make(map[string]*dbMetrics),
			indexes:   make(map[indexKey]*indexMetrics),
			tables:    make(map[tableKey]*tableMetrics),
			replApps:  make(map[string]*replStandbyAppMetrics),
			replSlots: make(map[string]*replSlotMetrics),
		},
		recheckSettingsEvery: time.Minute * 30,
		doSlowEvery:          time.Minute * 5,
	}
}

type Config struct {
	Vnode              string                 `yaml:"vnode,omitempty" json:"vnode"`
	UpdateEvery        int                    `yaml:"update_every,omitempty" json:"update_every"`
	AutoDetectionRetry int                    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	DSN                string                 `yaml:"dsn" json:"dsn"`
	Timeout            confopt.Duration       `yaml:"timeout,omitempty" json:"timeout"`
	CloudAuth          cloudauth.Config       `yaml:"cloud_auth" json:"cloud_auth"`
	DBSelector         string                 `yaml:"collect_databases_matching,omitempty" json:"collect_databases_matching"`
	XactTimeHistogram  []float64              `yaml:"transaction_time_histogram,omitempty" json:"transaction_time_histogram"`
	QueryTimeHistogram []float64              `yaml:"query_time_histogram,omitempty" json:"query_time_histogram"`
	MaxDBTables        int64                  `yaml:"max_db_tables" json:"max_db_tables"`
	MaxDBIndexes       int64                  `yaml:"max_db_indexes" json:"max_db_indexes"`
	Functions          pgfunc.FunctionsConfig `yaml:"functions,omitempty" json:"functions"`
}

type (
	Collector struct {
		collectorapi.Base
		Config `yaml:",inline" json:""`

		store         metrix.CollectorStore
		meter         metrix.SnapshotMeter
		srvInst       *serverInstruments
		chartTemplate string // charts.yaml with this job's histogram buckets

		xactTimeHistCounters  []metrix.SnapshotCounter
		queryTimeHistCounters []metrix.SnapshotCounter

		// db serves metrics and is reopened by collect after a failure. functionDB serves Functions: it is
		// created in Init, never replaced by a request, keeps no idle connection, and is closed (handle kept)
		// in Cleanup, so one side holding its single connection cannot stall the other. metricsDB publishes db
		// to Function requests, which share it until functionsShareMetricsUntil (Unix nanoseconds) after the
		// server refuses a metrics or Function connection. functionConnTurn admits one Function request at a time
		// to take a connection (functionDeps.Conn).
		db                         *sql.DB
		functionDB                 *sql.DB
		metricsDB                  atomic.Pointer[sql.DB]
		functionConnTurn           chan struct{}
		functionsShareMetricsUntil atomic.Int64
		dbConns                    map[string]*dbConn
		relations                  map[*sql.DB]*databaseRelations

		superUser            *bool
		canExecutePgLsDir    *bool
		pgIsInRecovery       *bool
		pgVersion            int
		dbSr                 matcher.Matcher
		recheckSettingsTime  time.Time
		recheckSettingsEvery time.Duration
		doSlowTime           time.Time
		doSlowEvery          time.Duration

		azureTokenProvider *cloudauth.TokenProvider

		mx *pgMetrics

		funcRouter funcapi.MethodHandler
	}
	dbConn struct {
		db         *sql.DB
		connStr    string
		connErrors int
		// retryAt delays the next connection attempt after the server refused one because of a connection limit.
		retryAt time.Time
	}
)

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	err := c.validateConfig()
	if err != nil {
		return fmt.Errorf("config validation: %v", err)
	}
	if err := c.CloudAuth.Validate(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}
	if c.CloudAuth.IsEnabled() {
		cred, err := c.CloudAuth.NewCredential()
		if err != nil {
			return fmt.Errorf("config validation: creating cloud auth credential: %v", err)
		}
		provider, err := cloudauth.NewTokenProvider(
			cred,
			[]string{sqladapter.AzurePostgreSQLAADScope},
			cloudauth.DefaultTokenRefreshMargin,
		)
		if err != nil {
			return fmt.Errorf("config validation: creating cloud auth token provider: %v", err)
		}
		c.azureTokenProvider = provider
	}

	sr, err := c.initDBSelector()
	if err != nil {
		return fmt.Errorf("config validation: %v", err)
	}
	c.dbSr = sr

	c.mx.xactTimeHist = newRunningTimeHistogram(c.XactTimeHistogram)
	c.mx.queryTimeHist = newRunningTimeHistogram(c.QueryTimeHistogram)
	c.xactTimeHistCounters = histogramBucketCounters(c.srvInst.xactTimeHist, len(c.mx.xactTimeHist.bounds))
	c.queryTimeHistCounters = histogramBucketCounters(c.srvInst.queryTimeHist, len(c.mx.queryTimeHist.bounds))
	tmpl, err := buildChartTemplate(c.mx.xactTimeHist.bounds, c.mx.queryTimeHist.bounds)
	if err != nil {
		return fmt.Errorf("building the chart template: %v", err)
	}
	c.chartTemplate = tmpl

	functionDB, err := c.newConnectionPool()
	if err != nil {
		return err
	}
	// A Function holds a server session only while its request runs, so on a server or role with few sessions
	// it cannot keep one that metrics need. Function requests are rare (the UI refreshes them every 10 seconds).
	functionDB.SetMaxIdleConns(0)
	c.functionDB = functionDB

	c.funcRouter = pgfunc.NewRouter(functionDeps{collector: c}, pgfunc.Config{
		Functions: c.Functions,
		Timeout:   c.Timeout.Duration(),
	})

	return nil
}

// Check runs a full collection without writing the metric store, so autodetection fails on the same errors as
// collection does.
func (c *Collector) Check(context.Context) error {
	return c.collect()
}

func (c *Collector) Collect(context.Context) error {
	if err := c.collect(); err != nil {
		return err
	}
	c.writeMetrics()
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return c.chartTemplate }

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
	// functionDB stays set after Close so an in-flight request fails with a closed-database error
	// instead of a nil dereference; sql.DB.Close tolerates a repeated Cleanup.
	if c.functionDB != nil {
		if err := c.functionDB.Close(); err != nil {
			c.Warningf("cleanup: error closing the PostgreSQL Function connection: %v", err)
		}
	}
	if c.db == nil {
		return
	}
	c.retireDatabaseRelations(c.db)
	if err := c.db.Close(); err != nil {
		c.Warningf("cleanup: error closing the primary PostgreSQL connection: %v", err)
	}
	c.db = nil

	c.relations = nil
	for dbname, conn := range c.dbConns {
		c.retireDatabaseRelations(conn.db)
		delete(c.dbConns, dbname)
		closeDBAndUnregisterConnConfig(conn.db, conn.connStr)
	}
}
