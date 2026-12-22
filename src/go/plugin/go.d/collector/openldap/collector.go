// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("openldap", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 1,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			URL:     "ldap://127.0.0.1:389",
			Timeout: confopt.Duration(time.Second * 2),
		},
		store:   store,
		monitor: newMonitorMetrics(store),
		newConn: newLdapConn,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	monitor metrix.SnapshotMeasureSetGauge

	conn    ldapConn
	newConn func(Config) ldapConn
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if c.URL == "" {
		return errors.New("empty LDAP server url")
	}
	if c.Username == "" {
		return errors.New("empty LDAP username")
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.readMonitor(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	values, err := c.readMonitor(ctx)
	if err != nil {
		return err
	}
	c.monitor.ObservePoint(metrix.MeasureSetPoint{Values: values})
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Cleanup(context.Context) {
	if c.conn != nil {
		if err := c.conn.disconnect(); err != nil {
			c.Warningf("error disconnecting ldap client: %v", err)
		}
		c.conn = nil
	}
}
