// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("dockerhub", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 5,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			HTTPConfig: web.HTTPConfig{
				RequestConfig: web.RequestConfig{
					URL: "https://hub.docker.com/v2/repositories",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(2 * time.Second),
				},
			},
		},
		store:   store,
		pullSum: store.Write().SnapshotMeter("").Gauge("pull_sum"),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	httpClient *http.Client
	store      metrix.CollectorStore
	pullSum    metrix.SnapshotGauge
	targets    []repositoryTarget
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	// initTargets reports an invalid url while it builds the repository URLs from it.
	if err := c.initTargets(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("create HTTP client: %w", err)
	}
	c.httpClient = client
	return nil
}

// Check succeeds when at least one repository answers. It writes no metrics.
func (c *Collector) Check(ctx context.Context) error {
	_, err := c.fetchRepositories(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	results, err := c.fetchRepositories(ctx)
	if err != nil {
		return err
	}
	c.writeMetrics(results)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
