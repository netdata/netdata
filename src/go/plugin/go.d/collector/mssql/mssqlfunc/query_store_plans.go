// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/showplan"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// Both readers fetch one extra character so an exact fit is distinguishable from a truncated statement.
// Keep display formatting separate. A cut through a number or an escaped quote can create a different literal.
type planQueryText string

func (q planQueryText) display() string {
	return strmutil.TruncateText(string(q), maxQueryTextLength)
}

func (q planQueryText) literals() showplan.Literals {
	if len(q) > maxQueryTextLength {
		return showplan.Literals{}
	}
	return showplan.LiteralsOf(string(q))
}

// queryStoreShapesSQL lists the plans of a database that meet a condition, each with the shape that tells different
// plans apart. Plans with the same operators have the same query_plan_hash, also after a new compile. A cursor has two
// plans in one group, one to open it and one to fetch from it, so its shape is both hashes.
func queryStoreShapesSQL(db queryStoreDatabase, condition string) string {
	const group = "OVER (PARTITION BY query_id, plan_group_id, CASE plan_group_id WHEN 0 THEN plan_id END)"
	return fmt.Sprintf(`
  SELECT plan_id, query_id, is_forced_plan, force_failure_count, last_force_failure_reason_desc,
         initial_compile_start_time,
         CONVERT(VARCHAR(18), MIN(query_plan_hash) %[2]s, 1)
           + CASE WHEN MIN(query_plan_hash) %[2]s <> MAX(query_plan_hash) %[2]s
                  THEN '-' + CONVERT(VARCHAR(18), MAX(query_plan_hash) %[2]s, 1) ELSE '' END AS shape
  FROM %[1]ssys.query_store_plan
  WHERE %[3]s
`, db.prefix, group, condition)
}

// queryStoreProcedures joins the names of the procedures, functions and triggers that contain the queries q. READPAST
// leaves the name empty while a transaction changes the object. A plain read, and OBJECT_NAME, wait until it ends.
// The name is also empty when the monitoring login cannot see the definition of the object.
const queryStoreProcedures = `
LEFT JOIN %[1]ssys.objects o WITH (READPAST) ON o.object_id = q.object_id
LEFT JOIN %[1]ssys.schemas s WITH (READPAST) ON s.schema_id = o.schema_id`

// queryStoreStatement names a query in the selector of Query Plan. It stands for all queries of the database with the
// same text and query hash, as a row of Top Queries does: Query Store has one for each procedure and set of options.
type queryStoreStatement struct {
	database string
	queryID  int64
}

func (s queryStoreStatement) optionID() string {
	id, _ := json.Marshal([]any{s.database, s.queryID}) // cannot fail for a string and a number
	return base64.RawURLEncoding.EncodeToString(id)
}

func parseQueryStoreStatement(optionID string) (queryStoreStatement, bool) {
	id, err := base64.RawURLEncoding.DecodeString(optionID)
	if err != nil {
		return queryStoreStatement{}, false
	}
	var statement queryStoreStatement
	parts := []any{&statement.database, &statement.queryID}
	if err := json.Unmarshal(id, &parts); err != nil || len(parts) != 2 {
		return queryStoreStatement{}, false
	}
	return statement, statement.database != "" && statement.queryID > 0
}

// noStatementID is the statement ID of a row that names databases without data. The dashboard offers the links of a
// table on every row. Without a value, Query Plan would show its first query, which has nothing to do with the row.
const noStatementID = "none"

// Columns for row links and row colors. The dashboard does not show them.
const (
	statementIDColumn = "statementId"
	planIDColumn      = "planId"
	rowOptionsColumn  = "rowOptions"
	rowIDColumn       = "rowId"
)

// queryPlanLink opens the query of a row in Query Plan. It returns nil when the operator turned Query Plan off.
// planColumn is empty for a link that leaves the choice of the plan to Query Plan.
func (r *router) queryPlanLink(name, help, planColumn string) []funcapi.RowLink {
	if r.cfg.QueryPlan.Disabled {
		return nil
	}
	link := funcapi.RowLink{
		Name:     name,
		Help:     help,
		Function: queryPlanFunction,
		Selections: []funcapi.RowLinkSelection{
			{
				Param:     funcapi.JobParamID,
				Selection: funcapi.JobParamID,
			},
			{
				Param:  paramStatement,
				Column: statementIDColumn,
			},
		},
	}
	if planColumn != "" {
		link.Selections = append(link.Selections, funcapi.RowLinkSelection{
			Param:  paramPlan,
			Column: planColumn,
		})
	}
	return []funcapi.RowLink{
		link,
	}
}

// addRowColumns adds the columns for the color and the identity of each row at index and index+1.
func addRowColumns(columns map[string]any, index int) {
	columns[rowOptionsColumn] = funcapi.Column{
		Index:         index,
		Name:          rowOptionsColumn,
		Type:          funcapi.FieldTypeNone,
		Visualization: funcapi.FieldVisualRowOptions,
		Dummy:         true,
	}.BuildColumn()
	columns[rowIDColumn] = funcapi.Column{
		Index:     index + 1,
		Name:      "Row ID",
		Type:      funcapi.FieldTypeString,
		UniqueKey: true,
		Filter:    funcapi.FieldFilterNone,
	}.BuildColumn()
}

func rowSeverity(severity string) map[string]any {
	return map[string]any{
		"severity": severity,
	}
}

// linkColumn describes a column that only row links use.
func linkColumn(index int, name string) map[string]any {
	return funcapi.Column{
		Index: index,
		Name:  name,
		Type:  funcapi.FieldTypeString,
		Dummy: true,
	}.BuildColumn()
}

// oneLine returns the start of a text without line breaks.
func oneLine(text string, limit int) string {
	return strmutil.TruncateText(
		strings.Join(strings.Fields(strmutil.TruncateText(text, maxQueryTextLength)), " "),
		limit,
	)
}

func formatShare(share float64) string {
	if share > 0 && share < 0.01 {
		return "<1%"
	}
	return fmt.Sprintf("%.0f%%", 100*share)
}

func formatMilliseconds(value float64) string {
	switch {
	case value >= 1000:
		return fmt.Sprintf("%.2f s", value/1000)
	case value >= 100:
		return fmt.Sprintf("%.0f ms", value)
	case value >= 1:
		return fmt.Sprintf("%.2f ms", value)
	default:
		return fmt.Sprintf("%.3f ms", value)
	}
}

func formatCount(count int64, one, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", count, many)
}

func formatUTC(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// formatPeriod leaves out what the end repeats from the start.
func formatPeriod(first, last time.Time) string {
	first, last = first.UTC().Truncate(time.Minute), last.UTC().Truncate(time.Minute)
	switch {
	case first.Equal(last):
		return formatUTC(first)
	case first.Format(time.DateOnly) == last.Format(time.DateOnly):
		return first.Format("2006-01-02 15:04") + " to " + last.Format("15:04 UTC")
	default:
		return first.Format("2006-01-02 15:04") + " to " + formatUTC(last)
	}
}

// A stored plan owns its compilation and forcing state even when another plan has the same operators.
type storedPlan struct {
	id, queryID   int64
	compiled      time.Time
	forced        bool
	forceFailures int64
	forceReason   string
}

// queryPlanShape aggregates runtime statistics across plans with the same operators.
type queryPlanShape struct {
	hash        string
	plans       []storedPlan // ascending by plan ID
	runs        int64
	duration    float64 // of all runs together, in milliseconds
	cpu         float64
	reads       float64
	rows        float64
	first, last time.Time // executions
}

// label describes a plan in the selector: 64% of time · 8.07 ms mean · 2402 runs · 2026-12-24 10:00 to
// 12:30 UTC · plan 14.
func (s queryPlanShape) label(allDuration float64, plan storedPlan) string {
	var parts []string
	if s.runs == 0 {
		parts = append(parts, "no recorded runs")
	} else {
		if allDuration > 0 {
			parts = append(parts, formatShare(s.duration/allDuration)+" of time")
		}
		parts = append(
			parts,
			formatMilliseconds(s.duration/float64(s.runs))+" mean",
			formatCount(s.runs, "run", "runs"),
			formatPeriod(s.first, s.last),
		)
	}
	parts = append(parts, fmt.Sprintf("plan %d", plan.id))
	if plan.forced {
		parts = append(parts, "forced")
	}
	return strings.Join(parts, " · ")
}

func (s queryPlanShape) latestPlan() storedPlan {
	return s.plans[len(s.plans)-1]
}

// displayPlan uses the requested plan for its shape and the latest plan for each other choice.
func (s queryPlanShape) displayPlan(id int64) (storedPlan, bool) {
	for _, plan := range s.plans {
		if plan.id == id {
			return plan, true
		}
	}
	return s.latestPlan(), false
}

// groupPlans adds up plans with the same shape. The shape with the most total time comes first.
func groupPlans(plans []queryPlanShape) []queryPlanShape {
	var shapes []queryPlanShape
	index := make(map[string]int)
	for _, plan := range plans {
		i, ok := index[plan.hash]
		if !ok {
			index[plan.hash] = len(shapes)
			shapes = append(shapes, plan)
			continue
		}
		s := &shapes[i]
		s.plans = append(s.plans, plan.plans...)
		if plan.runs > 0 {
			if s.runs == 0 || plan.first.Before(s.first) {
				s.first = plan.first
			}
			if plan.last.After(s.last) {
				s.last = plan.last
			}
		}
		s.runs += plan.runs
		s.duration += plan.duration
		s.cpu += plan.cpu
		s.reads += plan.reads
		s.rows += plan.rows
	}
	for i := range shapes {
		slices.SortFunc(shapes[i].plans, func(a, b storedPlan) int { return cmp.Compare(a.id, b.id) })
	}
	slices.SortStableFunc(shapes, func(a, b queryPlanShape) int {
		return cmp.Or(cmp.Compare(b.duration, a.duration), cmp.Compare(b.latestPlan().id, a.latestPlan().id))
	})
	return shapes
}
