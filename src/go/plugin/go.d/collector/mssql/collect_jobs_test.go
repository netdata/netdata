// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"math"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func jobRows() *sqlmock.Rows { return sqlmock.NewRows([]string{"id", "name", "enabled"}) }
func historyRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "run_status", "duration", "age", "failed_step"})
}
func activityRows() *sqlmock.Rows { return sqlmock.NewRows([]string{"id", "runtime"}) }

func jobValues(c *Collector, name string) map[string]float64 {
	values := make(map[string]float64)
	c.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
			if job, ok := labels.Get("job_name"); ok && job == name {
				values[metric] = value
			}
		})
	return values
}

func TestCollector_JobExecutions(t *testing.T) {
	for name, tc := range map[string]struct {
		last                   *sqlmock.Rows
		current                *sqlmock.Rows
		status                 string
		duration, age, runtime float64
		includeDisabled        bool
	}{
		"no history and idle": {
			last:     historyRows(),
			current:  activityRows(),
			status:   "unknown",
			duration: math.NaN(),
			age:      math.NaN(),
		},
		"succeeded": {
			last:     historyRows().AddRow("A", 1, 90, 30, 0),
			current:  activityRows().AddRow("a", 12),
			status:   "ok",
			duration: 90,
			age:      30,
			runtime:  12,
		},
		"failed step": {
			last:     historyRows().AddRow("A", 1, 120, 60, 1),
			current:  activityRows(),
			status:   "warning",
			duration: 120,
			age:      60,
		},
		"failed": {
			last:     historyRows().AddRow("a", 0, 8, 10, 0),
			current:  activityRows(),
			status:   "error",
			duration: 8,
			age:      10,
		},
		"disabled included": {
			last:            historyRows().AddRow("a", 3, 15, 20, 0),
			current:         activityRows(),
			status:          "canceled",
			duration:        15,
			age:             20,
			includeDisabled: true,
		},
		"unknown with null age": {
			last:     historyRows().AddRow("a", 9, 42, nil, 0),
			current:  activityRows(),
			status:   "unknown",
			duration: 42,
			age:      math.NaN(),
		},
		"history unavailable": {
			current:  activityRows().AddRow("a", 9),
			duration: math.NaN(),
			age:      math.NaN(),
			runtime:  9,
		},
		"activity unavailable": {
			last:     historyRows().AddRow("a", 1, 5, 16, 0),
			status:   "ok",
			duration: 5,
			age:      16,
			runtime:  math.NaN(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			c.CollectDisabledJobs = tc.includeDisabled
			expectServer(m, "16.0", 0)
			expectInstance(m)
			expectDatabases(m)
			history, current := queryJobLastExecutions, queryJobCurrentExecutions
			enabled := 1
			if tc.includeDisabled {
				history, current = queryJobLastExecutionsAll, queryJobCurrentExecutionsAll
				enabled = 0
			}
			m.ExpectQuery(queryJobs).WillReturnRows(jobRows().AddRow(" A ", " Backup ", enabled))
			if tc.last == nil {
				m.ExpectQuery(history).WillReturnError(errors.New("history unavailable"))
			} else {
				m.ExpectQuery(history).WillReturnRows(tc.last)
			}
			if tc.current == nil {
				m.ExpectQuery(current).WillReturnError(errors.New("activity unavailable"))
			} else {
				m.ExpectQuery(current).WillReturnRows(tc.current)
			}
			m.ExpectQuery(queryReplicationStatus).WillReturnError(errors.New("not configured"))
			require.NoError(t, collectCycle(t, c, t.Context()))
			got := jobValues(c, "Backup")
			want := map[string]float64{"job_enabled": float64(enabled), "job_disabled": float64(1 - enabled),
				"job_execution_duration": tc.duration, "job_execution_age": tc.age, "job_execution_current_time": tc.runtime}
			for _, status := range []string{"unknown", "ok", "warning", "error", "canceled"} {
				v := 0.0
				if tc.status == "" {
					v = math.NaN()
				} else if status == tc.status {
					v = 1
				}
				want["job_execution_status_"+status] = v
			}
			for key, value := range want {
				if math.IsNaN(value) {
					require.Contains(t, got, key)
					assert.True(t, math.IsNaN(got[key]), key)
					delete(got, key)
					delete(want, key)
				}
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestCollector_JobInventory(t *testing.T) {
	c, m := mockCollector(t)
	e := newEngine(t, c)
	expectServer(m, "16.0", 0)
	poll := func(rows *sqlmock.Rows, wantExecutions bool) chartengine.Plan {
		t.Helper()
		expectInstance(m)
		expectDatabases(m)
		if rows == nil {
			m.ExpectQuery(queryJobs).WillReturnError(errors.New("inventory unavailable"))
		} else {
			m.ExpectQuery(queryJobs).WillReturnRows(rows)
		}
		if wantExecutions {
			m.ExpectQuery(queryJobLastExecutions).WillReturnRows(historyRows().AddRow("a", 0, 3, 14, 0))
			m.ExpectQuery(queryJobCurrentExecutions).WillReturnRows(activityRows())
		}
		expectReplication(m)
		require.NoError(t, collectCycle(t, c, t.Context()))
		return planMetrics(t, c, e)
	}
	// Derive the administrative chart and execution charts from the change in eligibility.
	first := poll(jobRows().AddRow("a", "Backup", 0), false)
	status := createdForJob(first, "Backup")
	require.NotEmpty(t, status)
	assert.Equal(t, map[string]float64{"job_enabled": 0, "job_disabled": 1}, jobValues(c, "Backup"))
	both := poll(jobRows().AddRow("a", "Backup", 1).AddRow("b", "Backup copy", 1), true)
	execution := createdForJob(both, "Backup")
	copyIDs := createdForJob(both, "Backup copy")
	require.NotEmpty(t, execution)
	require.NotEmpty(t, copyIDs)
	assert.Empty(t, removedIDs(both))

	// An unreadable inventory is a gap even beyond normal store retention.
	for range 12 {
		gap := poll(nil, false)
		assert.Empty(t, removedIDs(gap))
		for _, job := range []string{"Backup", "Backup copy"} {
			values := jobValues(c, job)
			require.NotEmpty(t, values)
			for k, v := range values {
				assert.True(t, math.IsNaN(v), k)
			}
		}
	}
	partial := poll(jobRows().AddRow("a", "Backup", 0).AddRow("b", "Backup copy", nil), false)
	assert.ElementsMatch(t, execution, removedIDs(partial))
	assert.Equal(t, map[string]float64{"job_enabled": 0, "job_disabled": 1}, jobValues(c, "Backup"))
	assert.True(t, math.IsNaN(jobValues(c, "Backup copy")["job_enabled"]))

	back := poll(jobRows().AddRow("a", "Backup", 1), true)
	assert.ElementsMatch(t, copyIDs, removedIDs(back))
	assert.ElementsMatch(t, execution, createdForJob(back, "Backup"))
	assert.Empty(t, jobValues(c, "Backup copy"))
	renamed := poll(jobRows().AddRow("a", "Archive", 1), true)
	assert.ElementsMatch(t, append(status, execution...), removedIDs(renamed))
	archive := createdForJob(renamed, "Archive")
	require.NotEmpty(t, archive)
	assert.ElementsMatch(t, archive, removedIDs(poll(jobRows(), false)))
	assert.ElementsMatch(t, archive, createdForJob(poll(jobRows().AddRow("a", "Archive", 1), true), "Archive"))
}

func createdForJob(plan chartengine.Plan, job string) []string {
	var ids []string
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok && create.Labels["job_name"] == job {
			ids = append(ids, create.ChartID)
		}
	}
	return ids
}

func removedIDs(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if remove, ok := action.(chartengine.RemoveChartAction); ok {
			ids = append(ids, remove.ChartID)
		}
	}
	return ids
}
