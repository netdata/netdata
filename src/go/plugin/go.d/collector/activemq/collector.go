// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("activemq", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: defaultConfig(),
		store:  store,
		meter:  store.Write().SnapshotMeter(""),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store          metrix.CollectorStore
	meter          metrix.SnapshotMeter
	httpClient     *http.Client
	queues, topics destinationGroup
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	queues, err := newDestinationGroup("queue", c.QueuesFilter, c.MaxQueues)
	if err != nil {
		return fmt.Errorf("init queues filter: %w", err)
	}
	topics, err := newDestinationGroup("topic", c.TopicsFilter, c.MaxTopics)
	if err != nil {
		return fmt.Errorf("init topics filter: %w", err)
	}
	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("create HTTP client: %w", err)
	}
	c.httpClient = client
	c.queues, c.topics = queues, topics
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	if err := c.refresh(ctx); err != nil {
		return err
	}
	if len(c.queues.active) == 0 && len(c.topics.active) == 0 {
		return errors.New("no metrics collected")
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := c.refresh(ctx); err != nil {
		return err
	}
	c.queues.write()
	c.topics.write()
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
