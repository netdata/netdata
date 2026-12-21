// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

func init() {
	collectorapi.Register("bind", collectorapi.Creator{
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
		metrics: newCollectorMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics collectorMetrics

	httpClient *http.Client
	permitView matcher.Matcher
	useXML     bool
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.initEndpoint(); err != nil {
		return fmt.Errorf("invalid BIND configuration: %w", err)
	}
	views, err := matcher.NewSimplePatternsMatcher(c.PermitView)
	if err != nil {
		return fmt.Errorf("invalid permit_view: %w", err)
	}
	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("create HTTP client: %w", err)
	}
	c.httpClient = client
	c.permitView = views
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.serverStats(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	stats, err := c.serverStats(ctx)
	if err != nil {
		return err
	}
	c.metrics.observeServer(stats)
	for name, view := range stats.Views {
		if name != "" && c.permitView.MatchString(name) {
			c.metrics.observeView(name, view.Resolver, stats.sparse)
		}
	}
	return ctx.Err()
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
