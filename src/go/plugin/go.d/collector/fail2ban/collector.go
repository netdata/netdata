// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("fail2ban", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config: Config{
			Timeout: confopt.Duration(time.Second * 2),
		},
		store:  store,
		meter:  meter,
		banned: meter.Gauge("jail_currently_banned"),
		failed: meter.Gauge("jail_currently_failed"),
		now:    time.Now,
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store  metrix.CollectorStore
	meter  metrix.SnapshotMeter
	banned metrix.SnapshotGauge
	failed metrix.SnapshotGauge

	exec          fail2banClientCli
	now           func() time.Time
	nextDiscovery time.Time
	jails         []string
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	f2bClientExec, err := c.initFail2banClientCliExec()
	if err != nil {
		return fmt.Errorf("fail2ban-client exec initialization: %v", err)
	}
	c.exec = f2bClientExec

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	jails, err := c.collect(ctx)
	if err != nil {
		return err
	}
	if len(jails) == 0 {
		return errors.New("no metrics collected")
	}
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) Collect(ctx context.Context) error {
	jails, err := c.collect(ctx)
	if err != nil {
		return err
	}

	// An empty snapshot retires the last jail when it disappears between discoveries.
	for _, jail := range jails {
		labels := c.meter.LabelSet(metrix.Label{Key: "jail", Value: jail.name})
		c.banned.Observe(float64(jail.banned), labels)
		c.failed.Observe(float64(jail.failed), labels)
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
