// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssql

import (
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// getDSN returns the DSN from MSSQL_DSN environment variable.
// If not set, the test is skipped.
func getDSN(t *testing.T) string {
	dsn := os.Getenv("MSSQL_DSN")
	if dsn == "" {
		t.Skip("MSSQL_DSN environment variable not set")
	}
	return dsn
}

func TestIntegration_FullCollection(t *testing.T) {
	c := New()
	c.DSN = getDSN(t)
	c.Timeout = confopt.Duration(10 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	for range 3 {
		plan := collecttest.CollectPlan(t, c, engine)
		require.NotEmpty(t, plan.Actions)
		reader := c.MetricStore().Read()
		for _, metric := range []string{
			"batch_requests", "sql_compilations", "sql_recompilations",
			"user_connections", "blocked_processes", "memory_total",
		} {
			value, ok := reader.Value(metric, nil)
			require.True(t, ok, metric)
			assert.GreaterOrEqual(t, value, 0.0, metric)
			if metric == "user_connections" || metric == "memory_total" {
				assert.Positive(t, value, metric)
			}
		}
		if ratio, ok := reader.Value("buffer_cache_hit_ratio", nil); ok {
			assert.GreaterOrEqual(t, ratio, 0.0)
			assert.LessOrEqual(t, ratio, 100.0)
		}
		if life, ok := reader.Value("buffer_page_life_expectancy", nil); ok {
			assert.GreaterOrEqual(t, life, 0.0)
		}
		for _, name := range []string{"master", "tempdb", "msdb", "model"} {
			_, ok := reader.StateSet("database_state", metrix.Labels{
				"database": name,
			})
			assert.True(t, ok, name)
		}
		schedulers := map[string]float64{}
		for _, metric := range []string{
			"schedulers_online", "scheduler_runnable_tasks", "scheduler_runnable_tasks_max",
			"scheduler_work_queue", "scheduler_active_workers", "scheduler_current_workers",
		} {
			value, ok := reader.Value(metric, nil)
			require.True(t, ok, metric)
			assert.GreaterOrEqual(t, value, 0.0, metric)
			schedulers[metric] = value
		}
		assert.Positive(t, schedulers["schedulers_online"])
		assert.LessOrEqual(t, schedulers["scheduler_runnable_tasks_max"], schedulers["scheduler_runnable_tasks"])
		assert.LessOrEqual(t, schedulers["scheduler_active_workers"], schedulers["scheduler_current_workers"])
		reader.ForEachByName("wait_tasks", func(labels metrix.LabelView, value float64) {
			wait, _ := labels.Get("wait_type")
			category, _ := labels.Get("wait_category")
			assert.NotEmpty(t, wait)
			assert.Equal(t, waitCategory(wait), category)
			assert.Positive(t, value)
		})
	}
	c.Cleanup(t.Context())
	assert.Nil(t, c.db)
}

func TestIntegration_ErrorHandling(t *testing.T) {
	c := New()
	c.DSN = "sqlserver://127.0.0.1:0"
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	assert.Error(t, c.Check(t.Context()))
}
