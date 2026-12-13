// SPDX-License-Identifier: GPL-3.0-or-later

// Package pipeline runs an operator-provisioned pipeline in the bundled Collector.
package pipeline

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
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var charts string

// Config is the configuration of a pipeline job.
type Config struct {
	// ConfigFile names a native Collector YAML file in the pipelines directory.
	ConfigFile string `yaml:"config_file" json:"config_file"`
}

// Register adds the pipeline job to registry. worker is the bundled Collector
// executable; userDirs are the plugin's user configuration directories, whose
// pipelines subdirectories hold the files that jobs can select.
func Register(registry collectorapi.Registry, worker string, userDirs multipath.MultiPath) {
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
}

// Collector runs one Collector worker with the selected pipeline file and
// reports the worker's uptime.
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
	if err := validateConfigFile(c.ConfigFile); err != nil {
		return err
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

// validateConfigFile accepts only a plain YAML file name, so that a job,
// including one created through DynCfg, can select only files that an
// administrator provisioned in a pipelines directory.
func validateConfigFile(name string) error {
	isPlainName := filepath.IsLocal(name) && filepath.Base(name) == name && !strings.ContainsAny(name, "\\\r\n")
	if !isPlainName {
		return errors.New("config_file must be a YAML filename in the otelcol/pipelines directory")
	}
	switch filepath.Ext(name) {
	case ".yaml", ".yml":
		return nil
	default:
		return errors.New("config_file must end in .yaml or .yml")
	}
}

// Check can run alongside the current worker. Native validation does not start the pipelines.
func (c *Collector) Check(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, validateTimeout)
	defer cancel()
	p, lifetime, err := c.startWorker(ctx, "managed-validate", nil)
	if err != nil {
		return err
	}
	defer lifetime.Close()
	if err := p.Wait(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if parent.Err() == nil {
				return fmt.Errorf("Collector validation did not finish within %s: %w", validateTimeout, ctxErr)
			}
			return ctxErr
		}
		// Native diagnostics can contain values from the pipeline file.
		return fmt.Errorf("Collector validation failed for %q: %w (run netdata-otelcol validate as the netdata user for details)", c.ConfigFile, err)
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
