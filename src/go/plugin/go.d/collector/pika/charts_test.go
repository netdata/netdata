// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	creator, ok := collectorapi.DefaultRegistry.Lookup("pika")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	c := creator.CreateV2().(*Collector)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
	collecttest.AssertConfigSchemaMatchesMetadata(t, "config_schema.json", "metadata.yaml")
	// The form enables retries by default. File jobs opt in.
	collecttest.AssertConfigSchemaDefaults(t, creator, c.Config, "autodetection_retry")
}

func TestCollector_ChartLifecycle(t *testing.T) {
	full := string(readTestdata(t, "v3.4.0/info_all.txt"))
	client := &mockRedisClient{
		reply: full,
	}
	c := newTestCollector(t, client)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// A failed first poll must not publish the detection reply.
	client.err = errors.New("offline")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, client.err)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	client.err = nil
	client.reply = "# Command_Exec_Count\nGET:7"
	first := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, map[string][]int64{"GET": {7}}, observedValues(t, first))

	client.reply = full
	plan := collecttest.CollectPlan(t, c, engine)
	values := observedValues(t, plan)
	assert.NotContains(t, values, "GET")
	assert.Equal(t, []int64{2}, values["SET"])
	assert.Contains(t, values, "db0")

	// Outlast both default chart expiry and metric-store retention. Recovery
	// must update the original definitions, without stale or zero samples.
	client.reply = "arch_bits:64"
	for range 25 {
		plan = collecttest.CollectPlan(t, c, engine)
		assertOnlyUpdates(t, plan)
		assert.Empty(t, observedValues(t, plan))
	}
	client.reply = full
	recovered := collecttest.CollectPlan(t, c, engine)
	assertOnlyUpdates(t, recovered)
	assert.Equal(t, values, observedValues(t, recovered))
}

func observedValues(t *testing.T, plan chartengine.Plan) map[string][]int64 {
	t.Helper()
	values := make(map[string][]int64)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			assert.Empty(t, a.Labels, "commands and databases are dimensions")
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					values[v.Name] = append(values[v.Name], v.Int64)
				}
			}
		}
	}
	return values
}

func assertOnlyUpdates(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		assert.IsType(t, chartengine.UpdateChartAction{}, action)
	}
}
