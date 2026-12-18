// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/miekg/dns"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("dnsmasq", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Protocol: "udp",
			Address:  "127.0.0.1:53",
			Timeout:  confopt.Duration(time.Second),
		},
		store:   store,
		metrics: newCollectorMetrics(store),
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Protocol           string           `yaml:"protocol,omitempty"            json:"protocol"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	dnsClient dnsClient
	store     metrix.CollectorStore
	metrics   collectorMetrics
}

type dnsClient interface {
	ExchangeContext(ctx context.Context, msg *dns.Msg, address string) (*dns.Msg, time.Duration, error)
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	c.dnsClient = &dns.Client{
		Net:     c.Protocol,
		Timeout: c.Timeout.Duration(),
	}
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.collect(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	stats, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(stats)
	return nil
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}
