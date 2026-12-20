// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("typesense", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config:  defaultConfig(),
		store:   store,
		metrics: newMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics

	httpClient *http.Client

	// apiKeyRejected stops the stats requests after Typesense answers one with 401.
	apiKeyRejected bool
	// statsSeen is set by the first successful stats request; from then on, missing stats leave gaps.
	statsSeen bool
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(ctx); err != nil {
		return fmt.Errorf("check configuration: %w", err)
	}

	httpClient, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = httpClient

	if c.APIKey == "" {
		// The public message stays in the log of a job that uses a secret reference in another option.
		noKey := errors.New("'api_key' not set, collecting the health status only")
		c.Warning(dyncfg.NewPublicError(noKey.Error(), noKey))
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.scrape(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	res, err := c.scrape(ctx)
	if err != nil {
		return err
	}
	c.metrics.writeHealth(res.health)
	if c.statsSeen {
		c.metrics.writeStats(res.stats)
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
