// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatementChartIdentitySurvivesNameChanges(t *testing.T) {
	const readInterval = 10 * time.Second
	h := newStatementHarness(t, statementSourceV17)
	h.c.MaxStatements = 2
	renderer := newChartRenderer()
	expectRead := func(oldRole, numericRole int64) {
		a, b := entry(-42, oldRole), entry(-42, numericRole)
		a.userid, b.userid = 42010, 42011
		h.expectRead(a, b)
	}
	namesQuery := queryStatementNames([]uint32{5}, []uint32{42010, 42011})

	expectRead(100, 100)
	h.cycle(readInterval)
	renderer.plan(t, h.c)
	expectRead(101, 110)
	expectOwnStatements(t, h.mock, h.c.stmts.source)
	mockExpect(t, h.mock, namesQuery, []byte(` kind | oid | name
---
 database | 5 | app
 user | 42010 | old_role
 user | 42011 | 42010
`))
	h.cycle(readInterval)
	renderer.plan(t, h.c)
	originalCharts := make(map[string]*manifestChart)
	for id, chart := range renderer.charts {
		if chart.Context == "postgres.statement_calls_rate" {
			originalCharts[id] = chart
		}
	}
	require.Len(t, originalCharts, 2)

	// At the next ranking, the renamed database still has OID 5. The dropped role's entry remains in
	// pg_stat_statements, and its displayed OID now matches the active role's numeric name.
	for i := int64(1); i <= 30; i++ {
		expectRead(101, 110+i*10)
		if i == 30 {
			expectOwnStatements(t, h.mock, h.c.stmts.source)
			mockExpect(t, h.mock, namesQuery, []byte(` kind | oid | name
---
 database | 5 | renamed_app
 user | 42011 | 42010
`))
		}
		h.cycle(readInterval)
		if i < 30 {
			renderer.plan(t, h.c)
		}
	}
	type labeledCalls struct {
		labels map[string]string
		rate   float64
	}
	var got []labeledCalls
	for _, chart := range renderer.plan(t, h.c) {
		if chart.Context != "postgres.statement_calls_rate" {
			continue
		}
		require.Len(t, chart.Dims, 1)
		require.NotNil(t, chart.Dims[0].Value)
		got = append(got, labeledCalls{labels: chart.Labels, rate: *chart.Dims[0].Value})
	}
	require.Len(t, got, 2, "both OID pairs must publish separately when their names match")
	assert.ElementsMatch(t, []labeledCalls{
		{
			labels: map[string]string{
				"database_oid": "5", "user_oid": "42010", "queryid": "-42", "database": "renamed_app", "user": "42010",
			},
			rate: 0,
		},
		{
			labels: map[string]string{
				"database_oid": "5", "user_oid": "42011", "queryid": "-42", "database": "renamed_app", "user": "42010",
			},
			rate: 1,
		},
	}, got)
	currentCharts := make(map[string]*manifestChart)
	for id, chart := range renderer.charts {
		if chart.Context == "postgres.statement_calls_rate" {
			currentCharts[id] = chart
		}
	}
	require.ElementsMatch(t, slices.Collect(maps.Keys(originalCharts)), slices.Collect(maps.Keys(currentCharts)))
	for id, chart := range originalCharts {
		assert.Same(t, chart, currentCharts[id], "chart %s must update its labels in place", id)
	}
}
