// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("rabbitmq", collectorapi.Creator{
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

	// cluster is read once and kept for the life of the job.
	cluster *clusterMeta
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

	c.Debugf("using URL %s", c.RedactedURL())
	c.Debugf("using timeout: %s", c.Timeout)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	res, err := c.poll(ctx)
	if err != nil {
		return err
	}
	// Detection needs every enabled endpoint. It admits the entities it finds but writes no readings.
	c.updateEntities(res, probe)
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	res, err := c.poll(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if res == nil {
		return err
	}

	mode := complete
	if err != nil {
		mode = partial
		c.Limit("rabbitmq:partial", 1, time.Hour).Warningf("incomplete RabbitMQ poll: %v", err)
	}

	c.metrics.writeOverview(&res.overview, c.cluster.labelSet)
	c.updateEntities(res, mode)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
