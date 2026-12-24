// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"context"
	_ "embed"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("squidlog", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			Path:        "/var/log/squid/access.log",
			ExcludePath: "*.gz",
			ParserConfig: logs.ParserConfig{
				LogType: logs.TypeCSV,
				CSV: logs.CSVConfig{
					FieldsPerRecord:  -1,
					Delimiter:        " ",
					TrimLeadingSpace: true,
					Format:           nativeFormat,
					CheckField:       checkCSVFormatField,
					LazyQuotes:       true, // Squid does not escape quotes in URLs and MIME types
				},
			},
		},
		store: metrix.NewCollectorStore(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	file   *logs.Reader
	parser logs.Parser
	line   *logLine

	store   metrix.CollectorStore
	metrics *collectorMetrics
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	c.line = newEmptyLogLine()
	return nil
}

// Check opens the log and finds a line that the configured format fits. It starts over on every call, because a failed
// Check is repeated when autodetection_retry is set.
func (c *Collector) Check(context.Context) error {
	if err := c.openLog(); err != nil {
		return err
	}
	if err := c.initParser(); err != nil {
		return err
	}
	c.metrics = newCollectorMetrics(c.store)
	// The charts of this line's fields start now, even if the log gets no new lines for a while.
	c.metrics.addFields(c.line)
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {
	c.closeLog()
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
