// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("beanstalk", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config: Config{
			Address:      "127.0.0.1:11300",
			Timeout:      confopt.Duration(time.Second),
			TubeSelector: "*",
		},
		store:         store,
		serverMetrics: newServerMetrics(meter),
		tubeMetrics:   newTubeMetrics(meter),
		newConn:       newBeanstalkConn,
		now:           time.Now,
		trackedTubes:  make(map[string]*trackedTube),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store         metrix.CollectorStore
	serverMetrics serverMetrics
	tubeMetrics   tubeMetrics

	newConn func(Config, *logger.Logger) beanstalkConn
	conn    beanstalkConn // nil while disconnected

	now         func() time.Time
	tubeMatcher matcher.Matcher
	// The names of the selected tubes from the last list-tubes, when it ran. A tube found gone since is "".
	selectedTubes []string
	lastDiscovery time.Time
	// The tubes that have charts, by the chart ID part of their name. See trackTube.
	trackedTubes map[string]*trackedTube
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	tubeMatcher, err := c.initTubeSelector()
	if err != nil {
		return fmt.Errorf("invalid tube_selector: %w", err)
	}
	c.tubeMatcher = tubeMatcher

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.check(ctx)
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {
	c.disconnect()
}
