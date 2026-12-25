// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("fluentd", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: defaultConfig(),
		store:  metrix.NewCollectorStore(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics map[string]*pluginMetrics

	httpClient   *http.Client
	permitPlugin matcher.Matcher
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	pm, err := c.initPermitPluginMatcher()
	if err != nil {
		return fmt.Errorf("init permit_plugin_id: %w", err)
	}
	c.permitPlugin = pm

	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = client
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	plugins, err := c.fetchPlugins(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(plugins, c.shouldCollect) {
		return errors.New("no metrics collected")
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	plugins, err := c.fetchPlugins(ctx)
	if err != nil {
		return err
	}
	c.observePlugins(plugins)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
