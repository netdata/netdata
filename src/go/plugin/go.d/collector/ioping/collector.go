// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplate string

func init() {
	collectorapi.Register("ioping", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults:        collectorapi.Defaults{UpdateEvery: 1},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

const (
	modeRead  = "read"
	modeWrite = "write"
	modeBoth  = "both"
)

type modeSpec struct{}

func (modeSpec) Values() []string { return []string{modeRead, modeWrite, modeBoth} }
func (modeSpec) Default() string  { return modeRead }

type Config struct {
	Vnode       string                 `yaml:"vnode,omitempty" json:"vnode"`
	UpdateEvery int                    `yaml:"update_every,omitempty" json:"update_every"`
	Destination string                 `yaml:"destination" json:"destination"`
	Mode        confopt.Enum[modeSpec] `yaml:"mode" json:"mode"`
	RequestSize confopt.ByteSize       `yaml:"request_size" json:"request_size"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store      metrix.CollectorStore
	operations []operationProbe
}

type operationProbe struct {
	target  probeTarget
	latency metrix.SnapshotGauge
	probe   *probe
}

func New() *Collector {
	return &Collector{
		Config: Config{UpdateEvery: 1, Mode: modeRead, RequestSize: 4 * confopt.KiB},
		store:  metrix.NewCollectorStore(),
	}
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if c.UpdateEvery < 1 {
		return fmt.Errorf("update_every must be positive")
	}
	if !filepath.IsAbs(c.Destination) {
		return fmt.Errorf("destination must be an absolute path")
	}
	if err := c.Mode.Validate(); err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	if c.RequestSize < 1 || c.RequestSize > maxRequestSize {
		return fmt.Errorf("request_size must be between 1 byte and %s", confopt.ByteSize(maxRequestSize))
	}

	c.Cleanup(ctx)
	c.operations = nil
	mode := c.Mode.Normalized()
	meter := c.store.Write().SnapshotMeter("").Vec("destination", "request_size")
	for _, op := range []string{modeRead, modeWrite} {
		if mode != modeBoth && string(mode) != op {
			continue
		}
		c.operations = append(c.operations, operationProbe{
			target: probeTarget{
				destination:   c.Destination,
				requestSize:   int(c.RequestSize),
				operation:     op,
				directoryOnly: mode == modeBoth,
			},
			latency: meter.Gauge(op+"_latency_seconds", metrix.WithFloat(true)).WithLabelValues(c.Destination, c.RequestSize.String()),
		})
	}
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	for _, op := range c.operations {
		if err := op.target.check(ctx); err != nil {
			return fmt.Errorf("%s probe: %w", op.target.operation, err)
		}
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	var failures []error
	var failedOp string
	for i := range c.operations {
		if err := ctx.Err(); err != nil {
			return err
		}
		op := &c.operations[i]
		if err := op.collect(ctx); err != nil {
			failedOp = op.target.operation
			failures = append(failures, fmt.Errorf("%s probe: %w", failedOp, err))
		}
	}
	if len(failures) > 0 {
		err := errors.Join(failures...)
		if len(failures) == len(c.operations) {
			return err
		}
		c.Limit("ioping:"+failedOp, 1, time.Hour).Warning(err)
	}
	return ctx.Err()
}

func (op *operationProbe) collect(ctx context.Context) error {
	if op.probe == nil {
		p, err := op.target.open(ctx, true)
		if err != nil {
			return err
		}
		op.probe = p
	}
	elapsed, err := op.probe.measure(ctx)
	if err != nil {
		// Reopen only this operation on the next cycle.
		return errors.Join(err, op.close())
	}
	op.latency.Observe(elapsed.Seconds())
	return nil
}

func (op *operationProbe) close() error {
	if op.probe == nil {
		return nil
	}
	err := op.probe.close()
	op.probe = nil
	return err
}

func (c *Collector) Cleanup(context.Context) {
	for i := range c.operations {
		if err := c.operations[i].close(); err != nil {
			c.Warningf("closing probe: %v", err)
		}
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }
