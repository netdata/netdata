// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/elasticsearch/elasticsearchfunc"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("elasticsearch", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 5,
		},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: elasticsearchfunc.Methods,
		MethodHandler:   functionHandler,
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

	store      metrix.CollectorStore
	metrics    metrics
	httpClient *http.Client
	handler    funcapi.MethodHandler

	clusterName           string
	clusterLabels         metrix.LabelSet
	seenHealth, seenStats bool
	nodes, indices        map[string]metrix.LabelSet
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplateYAML }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(ctx); err != nil {
		return fmt.Errorf("check configuration: %w", err)
	}
	client, err := c.initHTTPClient(ctx)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = client
	c.handler = elasticsearchfunc.New(functionDeps{c})
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	ms, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.updateInventory(ms)
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	ms, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.updateInventory(ms)
	c.writeMetrics(ms)
	return nil
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.handler != nil {
		c.handler.Cleanup(ctx)
	}
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
