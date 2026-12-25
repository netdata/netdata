// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("web_log", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			ExcludePath:    "*.gz",
			GroupRespCodes: true,
			ParserConfig: logs.ParserConfig{
				LogType: typeAuto,
				CSV: logs.CSVConfig{
					FieldsPerRecord:  -1,
					Delimiter:        " ",
					TrimLeadingSpace: false,
					CheckField:       checkCSVFormatField,
				},
				LTSV: logs.LTSVConfig{
					FieldDelimiter: "\t",
					ValueDelimiter: ":",
				},
				RegExp: logs.RegExpConfig{},
				JSON:   logs.JSONConfig{},
			},
		},
		store: metrix.NewCollectorStore(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	urlPatterns  []*pattern
	customFields map[string][]*pattern

	file   *logs.Reader
	parser logs.Parser
	line   *logLine

	store         metrix.CollectorStore
	metrics       *collectorMetrics
	chartTemplate string
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	c.line = newEmptyLogLine()

	if err := c.initURLPatterns(); err != nil {
		return fmt.Errorf("url_patterns: %w", err)
	}
	if err := c.initCustomFields(); err != nil {
		return fmt.Errorf("custom_fields: %w", err)
	}
	if err := c.initCustomTimeFields(); err != nil {
		return fmt.Errorf("custom_time_fields: %w", err)
	}
	if err := c.initCustomNumericFields(); err != nil {
		// Not returned: the job runs without custom charts. Check fails only if the log has another custom field.
		c.Errorf("custom_numeric_fields: %v", err)
	}
	return nil
}

// Check opens the log and finds out what its lines have. It starts over on every call, because a failed Check is
// repeated when autodetection_retry is set.
func (c *Collector) Check(context.Context) error {
	if err := c.openLog(); err != nil {
		return err
	}
	if err := c.detectParser(); err != nil {
		return err
	}
	return c.initMetrics()
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {
	c.closeLog()
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return c.chartTemplate }
