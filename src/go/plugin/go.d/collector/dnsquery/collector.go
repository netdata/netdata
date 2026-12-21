// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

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

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplateYAML string

func init() {
	collectorapi.Register("dns_query", collectorapi.Creator{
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
			Timeout:     confopt.Duration(time.Second * 2),
			Network:     networkUDP,
			RecordTypes: []string{"A"},
			Port:        53,
		},
		store:   store,
		metrics: newQueryMetrics(store),
		newDNSClient: func(network string, timeout time.Duration) dnsClient {
			return &dns.Client{
				Net:     network,
				Timeout: timeout,
			}
		},
	}
}

type (
	Collector struct {
		collectorapi.Base
		Config `yaml:",inline" json:""`

		store   metrix.CollectorStore
		metrics queryMetrics
		queries []query

		dnsClient    dnsClient
		newDNSClient func(network string, timeout time.Duration) dnsClient
	}
	dnsClient interface {
		ExchangeContext(
			ctx context.Context,
			msg *dns.Msg,
			address string,
		) (response *dns.Msg, rtt time.Duration, err error)
	}
)

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	servers, err := c.initServers()
	if err != nil {
		return fmt.Errorf("init servers: %w", err)
	}
	c.queries = c.initQueries(servers)
	c.dnsClient = c.newDNSClient(string(c.Network.Normalized()), c.Timeout.Duration())

	return nil
}

func (c *Collector) Check(context.Context) error {
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {}
