// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"context"
	_ "embed"
	"errors"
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
	collectorapi.Register("nats", collectorapi.Creator{
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		JobConfigSchema: configSchema,
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config:    defaultConfig(),
		store:     store,
		metrics:   newMetrics(store),
		inventory: newInventory(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	httpClient *http.Client
	store      metrix.CollectorStore
	metrics    metrics
	inventory  inventory
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("URL required but not set")
	}
	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = client
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	res, err := c.poll(ctx)
	if err != nil {
		return err
	}
	// A partial first collection must retain the entities discovered by the probe.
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
		c.Limit("nats:partial", 1, time.Hour).Warningf("incomplete NATS poll: %v", err)
	}
	c.writeServer(res)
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
