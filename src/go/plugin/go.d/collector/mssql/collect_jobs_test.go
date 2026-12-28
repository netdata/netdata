// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"math"
	"strconv"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_JobExecutions(t *testing.T) {
	gap := math.NaN()

	tests := map[string]struct {
		disabled bool
		denied   bool          // the login can read only the jobs, so the other queries are not sent
		last     *sqlmock.Rows // nil: the query fails
		current  *sqlmock.Rows // nil: the query fails
		want     map[string]float64
	}{
		"never finished and idle": {
			last:    historyRows(),
			current: activityRows(),
			want: map[string]float64{
				"status_unknown": 1,
				"duration":       gap,
				"age":            gap,
			},
		},
		"succeeded and running": {
			last:    historyRows().AddRow("A", 1, 90, 30, 0),
			current: activityRows().AddRow("a", 12),
			want: map[string]float64{
				"status_ok":    1,
				"duration":     90,
				"age":          30,
				"current_time": 12,
			},
		},
		"succeeded with a failed step": {
			last:    historyRows().AddRow("A", 1, 120, 60, 1),
			current: activityRows(),
			want: map[string]float64{
				"status_warning": 1,
				"duration":       120,
				"age":            60,
			},
		},
		"failed": {
			last:    historyRows().AddRow("a", 0, 8, 10, 0),
			current: activityRows(),
			want: map[string]float64{
				"status_error": 1,
				"duration":     8,
				"age":          10,
			},
		},
		"canceled and disabled": {
			disabled: true,
			last:     historyRows().AddRow("a", 3, 15, 20, 0),
			current:  activityRows(),
			want: map[string]float64{
				"status_canceled": 1,
				"duration":        15,
				"age":             20,
			},
		},
		"unknown status without an age": {
			last:    historyRows().AddRow("a", 9, 42, nil, 0),
			current: activityRows(),
			want: map[string]float64{
				"status_unknown": 1,
				"duration":       42,
				"age":            gap,
			},
		},
		"history unavailable": {
			current: activityRows().AddRow("a", 9),
			want: map[string]float64{
				"status_unknown":  gap,
				"status_ok":       gap,
				"status_warning":  gap,
				"status_error":    gap,
				"status_canceled": gap,
				"duration":        gap,
				"age":             gap,
				"current_time":    9,
			},
		},
		"no permission on history and activity": {
			denied: true,
			want: map[string]float64{
				"status_unknown":  gap,
				"status_ok":       gap,
				"status_warning":  gap,
				"status_error":    gap,
				"status_canceled": gap,
				"duration":        gap,
				"age":             gap,
				"current_time":    gap,
			},
		},
		"activity unavailable": {
			last: historyRows().AddRow("a", 1, 5, 16, 0),
			want: map[string]float64{
				"status_ok":    1,
				"duration":     5,
				"age":          16,
				"current_time": gap,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			c.CollectDisabledJobs = test.disabled
			enabled, lastQuery, currentQuery := 1, queryJobLastExecutions, queryJobCurrentExecutions
			if test.disabled {
				enabled, lastQuery, currentQuery = 0, queryJobLastExecutionsAll, queryJobCurrentExecutionsAll
			}
			jobs := jobRows().AddRow(" A ", " Backup ", enabled)
			if test.denied {
				expectJobAccess(m, 1, 0, 0)
				m.ExpectQuery(queryJobs).WillReturnRows(jobs)
			} else {
				expectJobInventory(m).WillReturnRows(jobs)
				expectRowsOrError(m.ExpectQuery(lastQuery), test.last)
				expectRowsOrError(m.ExpectQuery(currentQuery), test.current)
			}

			require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
				c.collectJobs(ctx)
				return nil
			}))

			// The cases name only the fields that are not zero.
			want := map[string]string{
				"job_enabled":  formatValue(float64(enabled)),
				"job_disabled": formatValue(float64(1 - enabled)),
			}
			for _, field := range []string{
				"status_unknown", "status_ok", "status_warning", "status_error", "status_canceled",
				"duration", "age", "current_time",
			} {
				want["job_execution_"+field] = formatValue(test.want[field])
			}
			assert.Equal(t, want, jobValues(c, "Backup"))
		})
	}
}

func expectRowsOrError(query *sqlmock.ExpectedQuery, rows *sqlmock.Rows) {
	if rows == nil {
		query.WillReturnError(errors.New("unavailable"))
		return
	}
	query.WillReturnRows(rows)
}

// Job charts must survive an inventory that cannot be read, and must be removed as soon as a
// complete one no longer has the job.
func TestCollector_JobInventory(t *testing.T) {
	c, m := mockCollector(t)
	engine := collecttest.NewChartEngine(t, c)
	expectHadrEnabled(m, 0)
	denied := false
	// poll collects with the given inventory, or with a failing one when rows is nil.
	poll := func(rows *sqlmock.Rows, wantExecutions bool) chartengine.Plan {
		t.Helper()
		expectRequired(m)
		expectOptional(m)
		if denied {
			expectJobAccess(m, 0, 0, 0)
		} else {
			expectRowsOrError(expectJobInventory(m), rows)
		}
		if wantExecutions {
			m.ExpectQuery(queryJobLastExecutions).WillReturnRows(historyRows().AddRow("a", 0, 3, 14, 0))
			m.ExpectQuery(queryJobCurrentExecutions).WillReturnRows(activityRows())
		}
		expectReplication(m)
		expectLocks(m)
		return collecttest.CollectPlan(t, c, engine)
	}
	disabled := map[string]string{"job_enabled": "0", "job_disabled": "1"}

	// A disabled job has only the status chart. Enabling it adds the execution charts.
	statusCharts := createdJobCharts(poll(jobRows().AddRow("a", "Backup", 0), false), "Backup")
	require.NotEmpty(t, statusCharts)
	assert.Equal(t, disabled, jobValues(c, "Backup"))
	plan := poll(jobRows().AddRow("a", "Backup", 1).AddRow("b", "Backup copy", 1), true)
	executionCharts := createdJobCharts(plan, "Backup")
	copyCharts := createdJobCharts(plan, "Backup copy")
	require.NotEmpty(t, executionCharts)
	require.NotEmpty(t, copyCharts)
	assert.Empty(t, removedCharts(plan))

	// The query fails, or the login lost its permission: every chart stays and shows a gap.
	for _, denied = range []bool{false, true, false} {
		assert.Empty(t, removedCharts(poll(nil, false)))
		for _, job := range []string{"Backup", "Backup copy"} {
			values := jobValues(c, job)
			require.NotEmpty(t, values)
			for field, value := range values {
				assert.Equal(t, "NaN", value, field)
			}
		}
	}

	// A partial inventory: the readable job was disabled, the unreadable one shows a gap.
	plan = poll(jobRows().AddRow("a", "Backup", 0).AddRow("b", "Backup copy", nil), false)
	assert.ElementsMatch(t, executionCharts, removedCharts(plan))
	assert.Equal(t, disabled, jobValues(c, "Backup"))
	assert.Equal(t, "NaN", jobValues(c, "Backup copy")["job_enabled"])

	// A complete inventory without the copy removes its charts.
	plan = poll(jobRows().AddRow("a", "Backup", 1), true)
	assert.ElementsMatch(t, copyCharts, removedCharts(plan))
	assert.ElementsMatch(t, executionCharts, createdJobCharts(plan, "Backup"))
	assert.Empty(t, jobValues(c, "Backup copy"))

	// A renamed job keeps its ID but gets new charts.
	plan = poll(jobRows().AddRow("a", "Archive", 1), true)
	assert.ElementsMatch(t, append(statusCharts, executionCharts...), removedCharts(plan))
	archiveCharts := createdJobCharts(plan, "Archive")
	require.NotEmpty(t, archiveCharts)
	assert.ElementsMatch(t, archiveCharts, removedCharts(poll(jobRows(), false)))
}

// jobValues returns the metrics of a job as text, because NaN values never compare equal.
func jobValues(c *Collector, name string) map[string]string {
	values := make(map[string]string)
	c.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
			if job, ok := labels.Get("job_name"); ok && job == name {
				values[metric] = formatValue(value)
			}
		})
	return values
}

func formatValue(value float64) string { return strconv.FormatFloat(value, 'g', -1, 64) }

func createdJobCharts(plan chartengine.Plan, job string) []string {
	var ids []string
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok && create.Labels["job_name"] == job {
			ids = append(ids, create.ChartID)
		}
	}
	return ids
}

func removedCharts(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if remove, ok := action.(chartengine.RemoveChartAction); ok {
			ids = append(ids, remove.ChartID)
		}
	}
	return ids
}
