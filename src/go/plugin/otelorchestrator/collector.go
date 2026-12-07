// SPDX-License-Identifier: GPL-3.0-or-later

// Package otelorchestrator runs an operator-provisioned pipeline in the bundled Collector.
package otelorchestrator

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/multipath"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var charts string

type Config struct {
	ConfigFile string `yaml:"config_file" json:"config_file"`
}

func Registry(worker string, userDirs multipath.MultiPath) collectorapi.Registry {
	registry := collectorapi.Registry{}
	registry.Register("pipeline", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Config:          func() any { return &Config{} },
		CreateV2: func() collectorapi.CollectorV2 {
			store := metrix.NewCollectorStore()
			return &Collector{
				worker:   worker,
				userDirs: userDirs,
				store:    store,
				uptime:   store.Write().SnapshotMeter("").Gauge("worker_uptime"),
			}
		},
	})
	return registry
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	worker   string
	userDirs multipath.MultiPath
	path     string
	store    metrix.CollectorStore
	uptime   metrix.SnapshotGauge
	started  atomic.Pointer[time.Time]
}

var _ collectorapi.CollectorV2Runner = (*Collector)(nil)

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (*Collector) ChartTemplateYAML() string            { return charts }
func (*Collector) Cleanup(context.Context)              {}

func (c *Collector) Init(context.Context) error {
	// Only files provisioned in the administrator's pipeline directory can be selected by DynCfg.
	if !filepath.IsLocal(c.ConfigFile) || filepath.Base(c.ConfigFile) != c.ConfigFile || strings.ContainsAny(c.ConfigFile, "\\\r\n") {
		return errors.New("config_file must be a YAML filename in the otel-orchestrator/pipelines directory")
	}
	switch filepath.Ext(c.ConfigFile) {
	case ".yaml", ".yml":
	default:
		return errors.New("config_file must end in .yaml or .yml")
	}
	path, err := c.userDirs.Find(filepath.Join("pipelines", c.ConfigFile))
	if err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("config_file must refer to a regular file")
	}
	c.path, err = filepath.Abs(path)
	return err
}

// Check can run alongside the current worker. Native validation does not start the pipelines.
func (c *Collector) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, err := ndexec.StartUnprivilegedProcess(ctx, ndexec.ProcessOptions{}, c.worker, "validate", "--config=file:"+c.path)
	if err != nil {
		return err
	}
	if err := p.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Native diagnostics can contain values from the pipeline file.
		return fmt.Errorf("Collector validation failed for %q: %w (run netdata-otelcol validate locally for details)", c.ConfigFile, err)
	}
	return nil
}

func (c *Collector) Collect(context.Context) error {
	started := c.started.Load()
	if started == nil {
		return errors.New("Collector is not running")
	}
	c.uptime.Observe(time.Since(*started).Seconds())
	return nil
}
