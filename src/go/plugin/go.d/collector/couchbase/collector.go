// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/couchbase/couchbasefunc"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("couchbase", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 5,
		},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: couchbasefunc.Methods,
		MethodHandler: func(job collectorapi.RuntimeJob) funcapi.MethodHandler {
			c, ok := job.Collector().(*Collector)
			if !ok {
				return nil
			}
			return c.funcRouter
		},
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			HTTPConfig: web.HTTPConfig{
				RequestConfig: web.RequestConfig{
					URL: "http://127.0.0.1:8091",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
			Functions: FunctionsConfig{
				TopQueries: TopQueriesConfig{
					Limit: defaultTopQueriesLimit,
				},
			},
		},
		store:   store,
		metrics: newBucketMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	httpClient      *http.Client
	funcRouter      funcapi.MethodHandler
	store           metrix.CollectorStore
	metrics         bucketMetrics
	detectedBuckets map[string]struct{}
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(ctx); err != nil {
		return fmt.Errorf("check configuration: %w", err)
	}
	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = client
	c.funcRouter = couchbasefunc.New(web.DoHTTP(client), couchbasefunc.Config{
		Request:  c.RequestConfig,
		QueryURL: c.QueryURL,
		Disabled: c.Functions.TopQueries.Disabled,
		Timeout:  c.topQueriesTimeout(),
		Limit:    c.topQueriesLimit(),
	})
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	buckets, err := c.fetchBuckets(ctx)
	if err != nil {
		return err
	}
	// V1 defined dimensions during detection, even for buckets missing on the first poll.
	c.detectedBuckets = make(map[string]struct{}, len(buckets))
	for _, b := range buckets {
		c.detectedBuckets[b.Name] = struct{}{}
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	buckets, err := c.fetchBuckets(ctx)
	if err != nil {
		return err
	}
	for i := range buckets {
		b := &buckets[i]
		c.metrics.observe(b.Name, &b.BasicStats)
		delete(c.detectedBuckets, b.Name)
	}
	for name := range c.detectedBuckets {
		c.metrics.observe(name, nil)
	}
	c.detectedBuckets = nil
	return nil
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
