// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_Collect(t *testing.T) {
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
	expectAllMetrics(m)

	require.NoError(t, collectCycle(t, c, t.Context()))

	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	for _, action := range planMetrics(t, c, newEngine(t, c)).Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			assert.NotEqual(t, "model_hidden", action.Labels["database"], "internal databases have no charts")
		case chartengine.UpdateChartAction:
			for _, value := range action.Values {
				assert.False(t, value.IsEmpty, "%s %s", action.ChartID, value.Name)
			}
		}
	}

	reader := c.MetricStore().Read()
	for name, want := range map[string]float64{
		"user_connections":             15,
		"session_connections_internal": 26,
		"batch_requests":               502,
		"buffer_cache_hit_ratio":       86,
		"memory_total":                 1024 * 1024,
		"memory_connection":            78 * 1024,
	} {
		got, ok := reader.Value(name, nil)
		require.True(t, ok, name)
		assert.Equal(t, want, got, name)
	}
	database, ok := reader.StateSet("database_state", metrix.Labels{
		"database": "AppDB",
	})
	require.True(t, ok)
	assert.Equal(t, map[string]bool{
		"online":     true,
		"restoring":  false,
		"recovering": false,
		"pending":    false,
		"suspect":    false,
		"emergency":  false,
		"offline":    false,
	}, database.States)
}

func TestCollector_FailedCycleIsDiscarded(t *testing.T) {
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))

	m.ExpectQuery(querySessions).WillReturnRows(sqlmock.NewRows([]string{"user", "system"}).AddRow(999, 20))
	m.ExpectQuery(queryBlockedProcesses).WillReturnError(errors.New("permission denied"))
	require.ErrorContains(t, collectCycle(t, c, t.Context()), "blocked processes query failed: permission denied")
	value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("user_connections", nil)
	require.True(t, ok)
	assert.Equal(t, 15.0, value)

	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
}

func TestCollector_Replication(t *testing.T) {
	publication := metrix.Labels{
		"publisher_db": "AppDB",
		"publication":  "Pub",
	}

	tests := map[string]struct {
		prepare      func(sqlmock.Sqlmock)
		want         map[string]float64
		wantWarnings map[string]bool
	}{
		"all data": {
			prepare: expectReplication,
			want: map[string]float64{
				"replication_latency_avg":    10,
				"replication_latency_best":   2,
				"replication_latency_worst":  55,
				"replication_agents_running": 4,
				"replication_subscriptions":  11,
			},
			wantWarnings: map[string]bool{
				"expiration":          true,
				"latency":             false,
				"merge_expiration":    true,
				"merge_slow_duration": false,
				"merge_fast_duration": false,
				"merge_fast_speed":    false,
				"merge_slow_speed":    true,
			},
		},
		"no latency measured and no subscriptions": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryReplicationStatus).
					WillReturnRows(publicationRows().AddRow("AppDB", "Pub", 1, 0, 0, 999999, 0, 0))
				m.ExpectQuery(querySubscriptionCount).WillReturnError(errors.New("denied"))
			},
			want: map[string]float64{
				"replication_latency_avg":    0,
				"replication_latency_best":   0,
				"replication_latency_worst":  0,
				"replication_agents_running": 0,
			},
			wantWarnings: map[string]bool{
				"expiration":          false,
				"latency":             false,
				"merge_expiration":    false,
				"merge_slow_duration": false,
				"merge_fast_duration": false,
				"merge_fast_speed":    false,
				"merge_slow_speed":    false,
			},
		},
		"not a distributor": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryReplicationStatus).WillReturnError(errors.New("invalid object name"))
			},
		},
		"result interrupted": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryReplicationStatus).WillReturnRows(publicationRows().
					AddRow("AppDB", "Pub", 1, 0, 0, 0, 0, 0).
					RowError(0, errors.New("connection reset")))
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectServer(m, "16.0", 0)
			expectRequired(m)
			m.ExpectQuery(queryJobs).WillReturnRows(jobRows())
			test.prepare(m)

			// Replication is optional, so the cycle succeeds in every case.
			require.NoError(t, collectCycle(t, c, t.Context()))

			reader := c.MetricStore().Read()
			got := make(map[string]float64)
			reader.ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
				if name, ok := labels.Get("publication"); ok && name == "Pub" {
					got[metric] = value
				}
			})
			warnings, ok := reader.StateSet("replication_warning_status", publication)
			assert.Equal(t, test.wantWarnings != nil, ok)
			assert.Equal(t, test.wantWarnings, warnings.States)
			if test.want == nil {
				test.want = map[string]float64{}
			}
			assert.Equal(t, test.want, got)
		})
	}
}
