// SPDX-License-Identifier: GPL-3.0-or-later

// Package dns publishes node DNS metrics and supplies recent queries to the network viewer.
package dns

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnsshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var charts string

const defaultUpdateEvery = 10

type Config struct {
	QueryHistory *HistoryConfig `yaml:"query_history,omitempty" json:"query_history,omitempty"`
	UpdateEvery  int            `yaml:"update_every,omitempty" json:"update_every"`
}

func Register(reg collectorapi.Registry, history *dnshistory.Store) {
	reg.Register("dns", collectorapi.Creator{
		Defaults: collectorapi.Defaults{
			UpdateEvery:        defaultUpdateEvery,
			AutoDetectionRetry: 5,
			Disabled:           true,
		},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return New(history) },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

type packetReader interface {
	SetHistorySink(func(native.Event), func(native.HistoryCheckpoint))
	Pump() error
	Snapshot() (native.Snapshot, error)
	Close()
}

type publisher interface {
	Publish([]native.Flow) error
	Close()
}

func New(history *dnshistory.Store) *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		history:    history,
		Config:     Config{UpdateEvery: defaultUpdateEvery},
		store:      store,
		metrics:    newCollectorMetrics(store.Write().SnapshotMeter("")),
		openReader: func() (packetReader, error) { return native.Open() },
		openWriter: func(interval int) (publisher, error) { return dnsshm.Open(interval) },
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	history       *dnshistory.Store
	historyPolicy eventjournal.Policy
	store         metrix.CollectorStore
	metrics       collectorMetrics
	openReader    func() (packetReader, error)
	openWriter    func(int) (publisher, error)
	reader        packetReader
	writer        publisher
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (*Collector) ChartTemplateYAML() string            { return charts }
func (*Collector) Check(ctx context.Context) error      { return ctx.Err() }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "dns", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error {
	if c.UpdateEvery < 1 || c.UpdateEvery > 20 {
		return errors.New("update_every must be between 1 and 20 seconds")
	}
	if c.QueryHistory != nil {
		if c.QueryHistory.Enabled && c.history == nil {
			return errors.New("DNS history process service is unavailable")
		}
		policy, err := c.QueryHistory.policy()
		if err != nil {
			return fmt.Errorf("query_history: %w", err)
		}
		c.historyPolicy = policy
	}
	return ctx.Err()
}

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var startup *dnshistory.Run
	if c.QueryHistory != nil && c.QueryHistory.Enabled {
		startup = c.history.BeginStartup(c.historyPolicy)
		defer func() {
			if startup == nil || ctx.Err() == nil {
				return
			}
			// A retryable startup timeout also cancels the runtime context.
			if retryableStartupTimeout(ctx) {
				return
			}
			startup.End()
		}()
	} else if c.history != nil {
		c.history.EndStartup()
	}
	reader, err := c.openReader()
	if err != nil {
		return fmt.Errorf("start DNS packet capture: %w", err)
	}
	c.reader = reader
	if err := ctx.Err(); err != nil {
		return err
	}
	writer, err := c.openWriter(c.UpdateEvery)
	if err != nil {
		return fmt.Errorf("open DNS shared memory: %w", err)
	}
	c.writer = writer
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writer.Publish(nil); err != nil {
		return fmt.Errorf("publish initial DNS snapshot: %w", err)
	}
	if startup != nil {
		run, err := c.history.BeginCapture(ctx, c.historyPolicy, reader.SetHistorySink)
		if err != nil {
			return err
		}
		startup = nil
		defer func() {
			reader.SetHistorySink(nil, nil)
			if retryableStartupTimeout(ctx) {
				run.AwaitRetry()
			} else {
				run.End()
			}
		}()
	}
	ready()
	for ctx.Err() == nil {
		if err := reader.Pump(); err != nil {
			return fmt.Errorf("read DNS packets: %w", err)
		}
	}
	return ctx.Err()
}

func retryableStartupTimeout(ctx context.Context) bool {
	failure, ok := errors.AsType[*jobruntime.RunFailure](context.Cause(ctx))
	return ok && failure.Retryable() && !failure.AfterReady()
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil || c.writer == nil {
		return errors.New("DNS capture is unavailable")
	}
	snapshot, err := c.reader.Snapshot()
	if err != nil {
		return fmt.Errorf("snapshot DNS queries: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.writer.Publish(snapshot.Flows); err != nil {
		// A busy viewer or a full shared-memory mount can delay only the live
		// rows. Ownership and other unexpected errors still fail collection.
		if !errors.Is(err, syscall.ETIMEDOUT) && !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, syscall.EDQUOT) {
			return err
		}
		c.Limit("dns-live-publish", 1, time.Minute).Warningf("publish live DNS rows: %v", err)
	}
	c.metrics.observe(snapshot.Stats)
	return nil
}

// The framework joins acquisition and collection before releasing the job.
func (c *Collector) Cleanup(context.Context) {
	if c.writer != nil {
		c.writer.Close()
		c.writer = nil
	}
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}
