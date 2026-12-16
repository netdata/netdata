// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

// initAzureTokenProvider prepares Microsoft Entra ID tokens for PostgreSQL, where a token
// replaces the password. The SQL Server driver obtains its own tokens.
func (c *Collector) initAzureTokenProvider() error {
	if c.Driver != driverPostgres || !c.CloudAuth.IsProvider(cloudauth.ProviderAzureAD) {
		return nil
	}

	cred, err := c.CloudAuth.NewCredential()
	if err != nil {
		return err
	}
	provider, err := cloudauth.NewTokenProvider(
		cred,
		[]string{sqladapter.AzurePostgreSQLAADScope},
		cloudauth.DefaultTokenRefreshMargin,
	)
	if err != nil {
		return err
	}
	c.azureTokenProvider = provider
	return nil
}

// initMetrics builds the queries, instruments and chart templates. The configuration alone
// defines them: rows only decide which chart instances have values.
func (c *Collector) initMetrics() error {
	c.queries, c.blocks = nil, nil

	var spec chartengine.TemplateSetSpec
	if !c.FunctionOnly {
		spec.Entries = []chartengine.TemplateEntry{{
			ID:               "sql",
			ContextNamespace: "sql",
			Groups:           append(c.initMetricBlocks(), queryDurationCharts(c.Driver)),
		}}
	}

	templates, err := chartengine.NewTemplateSet(spec)
	if err != nil {
		return fmt.Errorf("prepare charts: %w", err)
	}
	c.templates = templates
	return nil
}

func (c *Collector) initMetricBlocks() []charttpl.Group {
	meter := c.store.Write().SnapshotMeter("")

	reusable := make(map[string]*query, len(c.Queries))
	for _, cfg := range c.Queries {
		reusable[cfg.ID] = c.addQuery(meter, cfg.ID, cfg.Query, fmt.Sprintf("query %q", cfg.ID))
	}

	var charts []charttpl.Group
	for i, cfg := range c.Metrics {
		var q *query
		if cfg.hasQueryRef() {
			q = reusable[cfg.QueryRef]
		} else {
			q = c.addQuery(meter, cfg.ID, cfg.Query, fmt.Sprintf("metrics[%d] (%q) query", i+1, cfg.ID))
		}

		block := newMetricBlock(meter, fmt.Sprintf("block_%d", i), c.baseLabels(), cfg)
		q.blocks = append(q.blocks, block)
		c.blocks = append(c.blocks, block)
		charts = append(charts, metricBlockCharts(c.Driver, block, cfg))
	}
	return charts
}

func (c *Collector) addQuery(meter metrix.SnapshotMeter, id, statement, title string) *query {
	q := &query{
		title:     title,
		statement: statement,
		duration: meter.WithLabels(
			metrix.Label{
				Key:   "driver",
				Value: c.Driver,
			},
			metrix.Label{
				Key:   "query_id",
				Value: id,
			},
		).Gauge(queryDurationMetric),
	}
	c.queries = append(c.queries, q)
	return q
}

// baseLabels returns the labels of every metric chart. A static label may replace "driver".
func (c *Collector) baseLabels() map[string]string {
	labels := map[string]string{"driver": c.Driver}
	for name, value := range c.StaticLabels {
		if name != "" {
			labels[name] = value
		}
	}
	return labels
}
