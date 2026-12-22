// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("filecheck", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			DiscoveryEvery: confopt.Duration(time.Minute),
		},
		now: time.Now,
		// A path that leaves the selection no longer needs its series or their descriptors.
		store: metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1), metrix.WithDescriptorGraceCycles(0)),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	now func() time.Time

	filesExclude matcher.Matcher
	dirsExclude  matcher.Matcher
	charts       pathCharts

	store         metrix.CollectorStore
	templates     *chartengine.TemplateSet
	files         []pathMetrics
	dirs          []pathMetrics
	lastDiscovery time.Time
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	if err := c.initExcludeMatchers(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	charts, err := loadPathCharts()
	if err != nil {
		return fmt.Errorf("load chart templates: %w", err)
	}
	c.charts = charts

	c.Debugf("monitored files: %v", c.Files.Include)
	c.Debugf("monitored dirs: %v", c.Dirs.Include)

	// The framework reads the template set before the first collection.
	return c.setMonitoredPaths(nil, nil)
}

func (c *Collector) Check(context.Context) error {
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {}
