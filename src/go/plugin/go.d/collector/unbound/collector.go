// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("unbound", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address:    "127.0.0.1:8953",
			ConfPath:   "/etc/unbound/unbound.conf",
			Timeout:    confopt.Duration(time.Second),
			Cumulative: false,
			UseTLS:     true,
			TLSConfig: tlscfg.TLSConfig{
				TLSCert:            "/etc/unbound/unbound_control.pem",
				TLSKey:             "/etc/unbound/unbound_control.key",
				InsecureSkipVerify: true,
			},
		},
		store:          store,
		metrics:        newMetrics(store),
		interfaceAddrs: net.InterfaceAddrs,
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	ConfPath           string           `yaml:"conf_path,omitempty"           json:"conf_path"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	Cumulative         bool             `yaml:"cumulative_stats"              json:"cumulative_stats"`
	UseTLS             bool             `yaml:"use_tls,omitempty"             json:"use_tls"`
	tlscfg.TLSConfig   `yaml:",inline" json:""`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store     metrix.CollectorStore
	metrics   *metrics
	templates *chartengine.TemplateSet

	client socket.Client

	interfaceAddrs func() ([]net.Addr, error) // this host's interface addresses, for the 'conf_path' locality check

	prevCacheMiss float64
	extended      bool
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if enabled := c.initConfig(); !enabled {
		return errors.New("remote control is disabled in the configuration file")
	}

	if err := c.initClient(ctx); err != nil {
		return fmt.Errorf("creating client: %v", err)
	}

	if err := c.initCharts(); err != nil {
		return err
	}

	c.Debugf("using address: %s, cumulative: %v, use_tls: %v, timeout: %s", c.Address, c.Cumulative, c.UseTLS, c.Timeout)
	if c.UseTLS {
		c.Debugf("using tls_skip_verify: %v, tls_key: %s, tls_cert: %s", c.InsecureSkipVerify, c.TLSKey, c.TLSCert)
	}

	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Check(ctx context.Context) error {
	// A job test or discovery probe must leave the running server's counters intact.
	stats, err := c.readStats(ctx, "stats_noreset")
	if err != nil {
		return err
	}
	if err := c.discover(stats); err != nil {
		return err
	}
	c.prevCacheMiss = stats.total["num.cachemiss"]
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	command := "stats"
	if c.Cumulative {
		command = "stats_noreset"
	}
	stats, err := c.readStats(ctx, command)
	if err != nil {
		return err
	}
	if err := c.discover(stats); err != nil {
		return err
	}
	c.writeStats(stats)
	return nil
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.client != nil {
		_ = c.client.Disconnect()
	}
}
