// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"
	_ "embed"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql/sqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("sql", collectorapi.Creator{
		CreateV2:          func() collectorapi.CollectorV2 { return New() },
		JobConfigSchema:   configSchema,
		Config:            func() any { return &Config{} },
		InstanceFunctions: sqlInstanceFunctions,
		MethodHandler:     sqlMethodHandler,
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			Driver:  "mysql",
			Timeout: confopt.Duration(time.Second * 5),
		},
		store: metrix.NewCollectorStore(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet
	queries   []preparedQuery

	dbMu     sync.RWMutex
	db       *sql.DB
	dbCtx    context.Context
	dbCancel context.CancelFunc

	funcTable funcapi.MethodHandler

	azureTokenProvider *cloudauth.TokenProvider
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return err
	}
	if c.CloudAuth.IsProvider(cloudauth.ProviderAzureAD) && c.Driver == "pgx" {
		cred, err := c.CloudAuth.NewCredential()
		if err != nil {
			return err
		}
		provider, err := cloudauth.NewTokenProvider(
			cred,
			[]string{sqladapter.AzurePostgreSQLAADScope},
			cloudauth.DefaultTokenRefreshMargin,
		)
		if err != nil {
			return err
		}
		c.azureTokenProvider = provider
	}

	if err := c.prepareQueries(); err != nil {
		return err
	}
	c.dbCtx, c.dbCancel = context.WithCancel(context.Background())
	c.funcTable = sqlfunc.New(functionDeps{
		c: c,
	}, c.Functions, c.Timeout.Duration())
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.poll(ctx, true)
}

func (c *Collector) Collect(ctx context.Context) error {
	if c.FunctionOnly {
		return nil
	}
	return c.poll(ctx, false)
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcTable != nil {
		c.funcTable.Cleanup(ctx)
	}
	// Cancel context first to signal in-flight queries to abort
	if c.dbCancel != nil {
		c.dbCancel()
	}

	// Acquire write lock - should be quick since queries are aborting
	c.dbMu.Lock()
	defer c.dbMu.Unlock()

	if c.db != nil {
		_ = c.db.Close()
		c.db = nil
	}
}
