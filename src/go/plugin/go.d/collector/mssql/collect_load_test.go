// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ActiveSessions(t *testing.T) {
	tests := map[string]struct {
		rows *sqlmock.Rows
		want map[string]float64
	}{
		"nothing runs": {
			rows: activeSessionRows(),
			want: map[string]float64{},
		},
		"one wait each": {
			rows: activeSessionRows().
				AddRow(51, true, "").
				AddRow(52, true, "SOS_SCHEDULER_YIELD").
				AddRow(53, true, "PAGEIOLATCH_SH").
				AddRow(54, true, "WRITELOG").
				AddRow(55, true, "HADR_SYNC_COMMIT").
				AddRow(56, true, "RESOURCE_SEMAPHORE_QUERY_COMPILE").
				AddRow(57, true, "MISCELLANEOUS"),
			want: map[string]float64{
				"cpu":         2,
				"buffer_io":   1,
				"tran_log_io": 1,
				"replication": 1,
				"other":       2,
			},
		},
		"idle sessions": {
			rows: activeSessionRows().
				AddRow(51, true, "WAITFOR").
				AddRow(52, true, "BROKER_RECEIVE_WAITFOR").
				AddRow(53, true, "SP_SERVER_DIAGNOSTICS_SLEEP").
				AddRow(54, true, "XE_LIVE_TARGET_TVF"),
			want: map[string]float64{},
		},
		"parallel query with a running worker": {
			rows: activeSessionRows().
				AddRow(51, true, "CXPACKET").
				AddRow(51, false, "PAGEIOLATCH_SH").
				AddRow(51, false, ""),
			want: map[string]float64{
				"cpu": 1,
			},
		},
		"parallel query whose workers wait for a lock": {
			rows: activeSessionRows().
				AddRow(51, false, "LCK_M_S").
				AddRow(51, false, "CXCONSUMER").
				AddRow(51, true, "CXPACKET"),
			want: map[string]float64{
				"lock": 1,
			},
		},
		"parallel query whose workers wait for each other": {
			rows: activeSessionRows().
				AddRow(51, true, "CXPACKET").
				AddRow(51, false, "CXCONSUMER"),
			want: map[string]float64{
				"parallelism": 1,
			},
		},
		"session with two requests": {
			rows: activeSessionRows().
				AddRow(51, true, "WAITFOR").
				AddRow(51, true, "ASYNC_NETWORK_IO"),
			want: map[string]float64{
				"network_io": 1,
			},
		},
		"workers of a system session": {
			rows: activeSessionRows().AddRow(9, false, "LCK_M_X"),
			want: map[string]float64{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			m.ExpectQuery(queryActiveSessions).WillReturnRows(test.rows)
			require.NoError(t, runCycle(t, c, t.Context(), c.collectActiveSessions))

			got := make(map[string]float64)
			dimensions := 0
			c.MetricStore().Read().ForEachSeries(func(metric string, _ metrix.LabelView, value float64) {
				dimensions++
				if value != 0 {
					got[strings.TrimPrefix(metric, "active_sessions_")] = value
				}
			})
			assert.Equal(t, test.want, got)
			assert.Equal(t, len(activityNames), dimensions, "every dimension has a value")
		})
	}
}

func TestCollector_OptionalFailureLeavesGap(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 0)
	expectRequired(m)
	m.ExpectQuery(queryActiveSessions).
		WillReturnRows(activeSessionRows().AddRow(51, true, "").RowError(0, errors.New("connection reset")))
	m.ExpectQuery(querySchedulers).WillReturnError(errors.New("permission denied"))
	m.ExpectQuery(queryTempdbSpace).WillReturnError(errors.New("permission denied"))
	m.ExpectQuery(queryBackups).WillReturnError(errors.New("permission denied"))
	m.ExpectQuery(queryJobs).WillReturnRows(jobRows())
	expectReplication(m)
	require.NoError(t, collectCycle(t, c, t.Context()))

	reader := c.MetricStore().Read()
	for _, name := range []string{"active_sessions_cpu", "cpu_user_ms", "tasks_waiting_cpu", "tempdb_space_free"} {
		_, ok := reader.Value(name, nil)
		assert.False(t, ok, name)
	}
	_, ok := reader.Value("user_connections", nil)
	assert.True(t, ok)
}
