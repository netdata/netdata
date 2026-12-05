// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// Plan selector choices besides engine plan IDs. Both stay valid for every statement: the dashboard keeps the
// selected ID when the statement changes, and stops requesting data when a response does not offer it.
const (
	paramPlan         = "plan"
	planChoiceAuto    = "auto"    // the recorded plan with the most total time, else the estimated generic plan
	planChoiceGeneric = "generic" // the estimated generic plan
)

type recordedPlanKind int

const (
	noRecorder recordedPlanKind = iota
	pgStatMonitorRecorder
	auroraRecorder
)

// planRecorder is where the statistics provider records the plans that executions used.
type planRecorder struct {
	kind         recordedPlanKind
	note         string   // why a statement can lack recorded plans, for the help text
	keys         []string // keys used to group statements from this recorder
	topLevelOnly bool     // charted statements on PostgreSQL 14+
	view         string   // the qualified pg_stat_monitor view
}

// pgsmPlanColumns are the pg_stat_monitor view columns a recorded plan read uses.
var pgsmPlanColumns = []string{"planid", "query_plan", "calls", "total_exec_time", "rows", bucketColumn}

// auroraPlanColumns are the aurora_stat_plans columns a recorded plan read uses, besides the identity keys.
var auroraPlanColumns = []string{
	"planid",
	"explain_plan",
	"plan_type",
	"plan_captured_time",
	"calls",
	"total_exec_time",
	"rows",
}

const (
	pgsmPlansNote = "pg_stat_monitor records plans only for SELECT statements that run while " +
		"pg_stat_monitor.pgsm_enable_query_plan is on (off by default)."
	pgssPlansNote   = "pg_stat_statements does not record plans. pg_stat_monitor and Aurora PostgreSQL can."
	auroraPlansNote = "Aurora PostgreSQL records plans in aurora_stat_plans while aurora_compute_plan_id is on."
)

// auroraPlansFunctionSQL finds Aurora's aurora_stat_plans(boolean) in pg_catalog, where only a superuser can create
// functions, and lists its result columns.
const auroraPlansFunctionSQL = `SELECT pg_catalog.has_function_privilege(p.oid, 'EXECUTE'),
  pg_catalog.current_setting('aurora_compute_plan_id', true), a.name
FROM pg_catalog.pg_proc p
LEFT JOIN LATERAL ROWS FROM (pg_catalog.unnest(p.proargnames), pg_catalog.unnest(p.proargmodes::pg_catalog.text[]))
  AS a(name, mode) ON a.mode = ANY (ARRAY['o', 'b', 't'])
WHERE p.pronamespace = 'pg_catalog'::pg_catalog.regnamespace AND p.proname = 'aurora_stat_plans'
  AND p.pronargs = 1 AND p.proargtypes[0] = 'pg_catalog.bool'::pg_catalog.regtype`

// detectRecordedPlans finds where the provider records plans. It never changes a capture setting.
func detectRecordedPlans(
	ctx context.Context,
	tx *sql.Tx,
	src statsView,
	view map[string]bool,
) (planRecorder, error) {
	if src.name == extPgStatMonitor {
		if missing := missingColumns(view, pgsmPlanColumns); len(missing) > 0 {
			return planRecorder{
				note: "The pg_stat_monitor view lacks the plan columns " + strings.Join(missing, ", ") + ".",
			}, nil
		}
		return planRecorder{
			kind: pgStatMonitorRecorder,
			note: pgsmPlansNote,
			view: src.qualifiedView(),
		}, nil
	}

	rows, err := tx.QueryContext(ctx, auroraPlansFunctionSQL)
	if err != nil {
		return planRecorder{}, err
	}
	defer func() { _ = rows.Close() }()
	var found, canExecute bool
	var setting sql.NullString
	columns := make(map[string]bool)
	for rows.Next() {
		var name sql.NullString
		if err := rows.Scan(&canExecute, &setting, &name); err != nil {
			return planRecorder{}, err
		}
		found = true
		if name.Valid {
			columns[name.String] = true
		}
	}
	if err := rows.Err(); err != nil {
		return planRecorder{}, err
	}

	switch {
	case !found:
		return planRecorder{
			note: pgssPlansNote,
		}, nil
	case !canExecute:
		return planRecorder{
			note: auroraPlansNote + " The monitoring user cannot execute pg_catalog.aurora_stat_plans.",
		}, nil
	case setting.String != "on":
		return planRecorder{
			note: auroraPlansNote + " It is off on this server.",
		}, nil
	}
	if missing := missingColumns(columns, append(identityKeys(view), auroraPlanColumns...)); len(missing) > 0 {
		return planRecorder{
			note: "pg_catalog.aurora_stat_plans lacks the columns " + strings.Join(missing, ", ") + ".",
		}, nil
	}
	return planRecorder{
		kind: auroraRecorder,
		note: auroraPlansNote,
	}, nil
}

func missingColumns(have map[string]bool, want []string) []string {
	var missing []string
	for _, name := range want {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

func (r planRecorder) name() string {
	if r.kind == auroraRecorder {
		return "Aurora PostgreSQL (aurora_stat_plans)"
	}
	return "pg_stat_monitor"
}

// planCountColumn is the private statement column that counts pg_stat_monitor plan IDs in the existing grouping.
func (r planRecorder) planCountColumn() (statementColumn, bool) {
	col := statementColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name: "recordedPlans",
		},
		agg: aggDistinctCount,
		src: "planid",
	}
	return col, r.kind == pgStatMonitorRecorder
}

// topLevelFilter limits recorded-plan reads to the same executions as the statement lookup.
func (r planRecorder) topLevelFilter(alias string) string {
	if r.topLevelOnly {
		return " AND " + alias + ".toplevel"
	}
	return ""
}

// planCountSQL returns what a statement read adds to count each statement's recorded plans: a CTE, its join and the
// count expression. Aurora keeps plans outside the statistics view, so one grouped read serves all listed rows.
func (r planRecorder) planCountSQL() (cte, join, count string) {
	switch r.kind {
	case pgStatMonitorRecorder:
		return "", "", `s."recordedPlans"`
	case auroraRecorder:
		cte = `, aurora_plans AS MATERIALIZED (
  SELECT ` + rowIDSQL(r.keys, "a.") + ` AS "rowId", pg_catalog.count(DISTINCT a.planid) AS n
  FROM pg_catalog.aurora_stat_plans(false) a
  WHERE a.plan_type::pg_catalog.text = ANY (ARRAY['estimate', 'actual'])` + r.topLevelFilter("a") + `
  GROUP BY 1
)`
		return cte, ` LEFT JOIN aurora_plans ap ON ap."rowId" = s."rowId"`, "COALESCE(ap.n, 0)"
	default:
		return "", "", "0"
	}
}

// statementPlansSQL groups the recorded plans of one statement ($3, its Row ID) by plan ID. Plans with the same ID have
// the same text in both sources: pg_stat_monitor hashes the text, and Aurora keeps one row per plan.
func (r planRecorder) statementPlansSQL(limit int) string {
	var group string
	switch r.kind {
	case pgStatMonitorRecorder:
		group = `SELECT s.planid::pg_catalog.text AS planid, pg_catalog.sum(s.calls)::pg_catalog.int8 AS calls,
    pg_catalog.sum(s.total_exec_time)::pg_catalog.float8 AS total_time, pg_catalog.sum(s.rows)::pg_catalog.int8 AS rows,
    pg_catalog.max(s.bucket_start_time) AS seen, pg_catalog.max(s.query_plan) AS plan_text
  FROM ` + r.view + ` s
  WHERE s.cmd_type <> 0 AND s.planid IS NOT NULL AND ` + rowIDSQL(r.keys, "s.") + ` = $3
  GROUP BY s.planid`
	case auroraRecorder:
		group = `SELECT a.planid::pg_catalog.text AS planid, pg_catalog.sum(a.calls)::pg_catalog.int8 AS calls,
    pg_catalog.sum(a.total_exec_time)::pg_catalog.float8 AS total_time, pg_catalog.sum(a.rows)::pg_catalog.int8 AS rows,
    pg_catalog.max(a.plan_captured_time) AS seen, pg_catalog.max(a.explain_plan) AS plan_text
  FROM pg_catalog.aurora_stat_plans(true) a
  WHERE a.plan_type::pg_catalog.text = ANY (ARRAY['estimate', 'actual']) AND ` + rowIDSQL(r.keys, "a.") + ` = $3
  GROUP BY a.planid`
	}
	// Only the top plan and the requested one need their text.
	return verifiedStatsReadSQL + `SELECT p.planid, p.calls, p.total_time, p.rows, p.seen,
  pg_catalog.split_part(p.plan_text, E'\n', 1), CASE WHEN p.rank = 1 OR p.planid = $4 THEN p.plan_text END,
  pg_catalog.octet_length(p.plan_text), p.all_time, verified.ok
FROM verified LEFT JOIN (
  SELECT g.*, pg_catalog.row_number() OVER (ORDER BY g.total_time DESC NULLS LAST, g.planid) AS rank,
    pg_catalog.sum(g.total_time) OVER () AS all_time
  FROM (` + group + `) g
  WHERE g.plan_text IS NOT NULL AND g.plan_text <> '` + insufficientPrivilegeText + `'
) p ON verified.ok AND (p.rank <= ` + strconv.Itoa(limit) + ` OR p.planid = $4)
ORDER BY p.rank`
}

// recordedPlanSummary is a plan the provider recorded for the selected statement, with the statistics of its
// executions.
type recordedPlanSummary struct {
	id        string // the engine plan ID
	calls     int64
	totalTime float64 // milliseconds
	rows      int64
	seen      time.Time // pg_stat_monitor: start of the latest bucket; Aurora: capture time
	firstLine string
	text      string // read for the top plan and the requested one
	textBytes int64
	allTime   float64 // total time of all recorded plans of the statement
}

// readStatementPlans returns the statement's recorded plans ranked by total time, up to limit, plus the requested plan
// when it ranks lower.
func (s *statsViewReader) readStatementPlans(
	ctx context.Context,
	rowID, requested string,
	limit int,
) ([]recordedPlanSummary, error) {
	rows, err := s.tx.QueryContext(
		ctx,
		s.recorded.statementPlansSQL(limit),
		s.view.extensionOID,
		s.view.viewOID,
		rowID,
		requested,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var plans []recordedPlanSummary
	for rows.Next() {
		var id, firstLine, text sql.NullString
		var calls, planRows, textBytes sql.NullInt64
		var totalTime, allTime sql.NullFloat64
		var seen sql.NullTime
		var verified bool
		err := rows.Scan(&id, &calls, &totalTime, &planRows, &seen, &firstLine, &text, &textBytes, &allTime, &verified)
		if err != nil {
			return nil, err
		}
		if !verified {
			return nil, errStatsViewChanged
		}
		if !id.Valid {
			continue
		}
		plans = append(plans, recordedPlanSummary{
			id:        id.String,
			calls:     calls.Int64,
			totalTime: totalTime.Float64,
			rows:      planRows.Int64,
			seen:      seen.Time,
			firstLine: strings.ToValidUTF8(firstLine.String, "�"),
			text:      strings.ToValidUTF8(text.String, "�"),
			textBytes: textBytes.Int64,
			allTime:   allTime.Float64,
		})
	}
	return plans, rows.Err()
}

// parsePlanChoice reads the plan selector of a data request: auto when omitted.
func parsePlanChoice(params funcapi.RawParams) (string, error) {
	if !params.Has(paramPlan) {
		return planChoiceAuto, nil
	}
	choice, err := params.String(paramPlan)
	if err != nil {
		return "", err
	}
	if choice == planChoiceAuto || choice == planChoiceGeneric {
		return choice, nil
	}
	if id, err := strconv.ParseInt(choice, 10, 64); err == nil && strconv.FormatInt(id, 10) == choice {
		return choice, nil
	}
	return "", errors.New("not auto, generic or a recorded plan ID")
}

// choosePlan reads the statement's recorded plans and resolves the plan choice. With no recorded plan to show, the
// selection explains the statement.
func (s *statsViewReader) choosePlan(
	ctx context.Context,
	timeout functionTimeout,
	request *queryPlanRequest,
	choice string,
	limit int,
) *funcapi.FunctionResponse {
	stmt := request.statement
	request.choice = choice
	if stmt.recordedPlans > 0 {
		requested := ""
		if choice != planChoiceAuto && choice != planChoiceGeneric {
			requested = choice
		}
		plans, err := s.readStatementPlans(ctx, stmt.rowID, requested, limit)
		if err != nil {
			return s.readError(ctx, timeout, err, "failed to read recorded plans")
		}
		request.plans = plans
	}

	switch choice {
	case planChoiceGeneric:
		if stmt.refusal != "" {
			return funcapi.ErrorResponse(
				400,
				"Netdata does not explain this statement: %s. Choose a recorded plan instead.",
				stmt.refusal,
			)
		}
	case planChoiceAuto:
		if len(request.plans) > 0 {
			request.recorded = &request.plans[0]
			return nil
		}
		// The statement was chosen for recorded plans that are gone. Explaining it needs its checked complete text.
		if stmt.previewOnly && stmt.refusal == "" {
			full, err := s.statementsByID(ctx, []string{stmt.rowID})
			if err != nil {
				return s.readError(ctx, timeout, err, "failed to look up the statement")
			}
			checked, ok := full[stmt.rowID]
			if !ok {
				return funcapi.ErrorResponse(
					404,
					"the statement is no longer in %s. Request info again to refresh the statement choices.",
					s.view.name,
				)
			}
			checked.recordedPlans = stmt.recordedPlans
			*stmt = checked
		}
		if stmt.refusal != "" {
			return funcapi.ErrorResponse(404, "the recorded plans of this statement are no longer in %s. "+
				"Request info again to refresh the statement choices.", s.recorded.name())
		}
	default:
		i := slices.IndexFunc(request.plans, func(p recordedPlanSummary) bool { return p.id == choice })
		if i < 0 {
			return funcapi.ErrorResponse(404, "plan %s is not among the recorded plans of this statement in %s: "+
				"it may belong to another statement or have left the view. Choose auto, or request info again to "+
				"refresh the plan choices.", choice, s.recorded.name())
		}
		request.recorded = &request.plans[i]
	}
	return nil
}

func planParam(options []funcapi.ParamOption) funcapi.ParamConfig {
	return funcapi.ParamConfig{
		ID:   paramPlan,
		Name: "Plan",
		Help: "auto (the default) shows the recorded plan with the most total execution time, or the estimated generic plan " +
			"when the statement has no recorded plan. generic asks PostgreSQL for the estimated generic plan. " +
			"The other choices are plans pg_stat_monitor or Aurora PostgreSQL recorded for the statement's executions, " +
			"ranked by total execution time, up to functions.top_queries.limit. A requested plan that ranks lower is " +
			"added as one extra choice.",
		Selection:  funcapi.ParamSelect,
		Options:    options,
		UniqueView: true,
	}
}

// planOptions offers auto and generic, then the statement's recorded plans. The displayed choice is the default.
func (s queryPlanRequest) planOptions() []funcapi.ParamOption {
	if s.statement == nil {
		return []funcapi.ParamOption{
			{
				ID:      planChoiceAuto,
				Name:    "Automatic: the recorded plan with the most time, else the estimated generic plan",
				Default: true,
			},
			{ID: planChoiceGeneric, Name: "Estimated generic plan"},
		}
	}
	auto := funcapi.ParamOption{
		ID:   planChoiceAuto,
		Name: "Automatic: estimated generic plan (no recorded plan)",
	}
	if len(s.plans) > 0 {
		auto.Name = "Automatic: recorded plan " + s.plans[0].id + " (the most time)"
	}
	generic := funcapi.ParamOption{
		ID:   planChoiceGeneric,
		Name: "Estimated generic plan",
	}
	if reason := s.notExplained(); reason != "" {
		generic.Name += " (not explained: " + reason + ")"
		generic.Disabled = true
	}
	options := []funcapi.ParamOption{auto, generic}
	for _, plan := range s.plans {
		options = append(options, funcapi.ParamOption{
			ID:   plan.id,
			Name: plan.label(s.recorder.kind),
		})
	}
	for i := range options {
		options[i].Default = options[i].ID == s.choice
	}
	return options
}

const maxPlanRootLabelLength = 64

// label includes the latest bucket start for pg_stat_monitor or the capture time for Aurora.
// pg_stat_monitor can list one plan per literal value; the first node and the time share tell them apart.
func (p recordedPlanSummary) label(kind recordedPlanKind) string {
	var b strings.Builder
	root := strmutil.TruncateText(explain.TextRootLabel(p.firstLine), maxPlanRootLabelLength)
	fmt.Fprintf(&b, "Plan %s: %s · %s", p.id, root, countCalls(p.calls))
	if p.calls > 0 {
		fmt.Fprintf(&b, " · %s mean", formatMillis(p.totalTime/float64(p.calls)))
	}
	if p.allTime > 0 {
		fmt.Fprintf(&b, " · %s of recorded time", formatShare(p.totalTime/p.allTime))
	}
	if !p.seen.IsZero() {
		seen := "latest bucket started"
		if kind == auroraRecorder {
			seen = "captured"
		}
		fmt.Fprintf(&b, " · %s %s", seen, p.seen.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return b.String()
}

func countCalls(n int64) string {
	if n == 1 {
		return "1 call"
	}
	return fmt.Sprintf("%d calls", n)
}

// formatShare shows a fraction as a whole percentage, and a nonzero share below 1% as "<1%".
func formatShare(f float64) string {
	if f > 0 && f < 0.01 {
		return "<1%"
	}
	return fmt.Sprintf("%.0f%%", 100*f)
}

func formatMillis(ms float64) string {
	switch {
	case ms >= 1000:
		return fmt.Sprintf("%.2f s", ms/1000)
	case ms >= 100:
		return fmt.Sprintf("%.0f ms", ms)
	case ms >= 1:
		return fmt.Sprintf("%.2f ms", ms)
	default:
		return fmt.Sprintf("%.3f ms", ms)
	}
}

// recordedPlanResponse shows the selected recorded plan. No planner runs and no target connection opens.
func recordedPlanResponse(request *queryPlanRequest) *funcapi.FunctionResponse {
	plan := request.recorded
	rows := explain.ParseText(plan.text)
	truncated := request.recorder.kind == pgStatMonitorRecorder && plan.textBytes >= explain.PgsmPlanTextLimit
	if truncated {
		rows = append(rows, explain.Row{
			ID:      len(rows) + 1,
			Node:    fmt.Sprintf("(plan cut: pg_stat_monitor keeps at most %d bytes of plan text)", explain.PgsmPlanTextLimit),
			Details: "The rest of the recorded plan is missing.",
		})
	}
	cs := planColumnSet()
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              recordedPlanHelp(request, rows, truncated),
		Columns:           cs.BuildColumns(),
		Data:              planData(rows),
		DefaultSortColumn: "rowId",
	}
}

// recordedPlanHelp describes the recorded plan: where it comes from, its statistics, its limits and the statement.
func recordedPlanHelp(request *queryPlanRequest, rows []explain.Row, truncated bool) string {
	plan, stmt, src := request.recorded, request.statement, request.recorder
	var b strings.Builder
	fmt.Fprintf(
		&b,
		"Recorded plan %s from %s: a plan PostgreSQL used for executions of this statement, as recorded then. "+
			"It is not an estimate made now.\n\n",
		plan.id,
		src.name(),
	)
	switch src.kind {
	case pgStatMonitorRecorder:
		b.WriteString(
			"pg_stat_monitor records the plan text without costs, so the cost, row and width columns are empty. " +
				"Its plan ID changes with the literal values in the plan, so one statement can have many similar plans.\n",
		)
	case auroraRecorder:
		fmt.Fprintf(
			&b,
			"Aurora captured this plan %s. Aurora normalizes the statement text, but the plan text keeps the "+
				"literal values of the execution it captured.\n",
			auroraCaptureContent(rows),
		)
	}
	fmt.Fprintf(&b, "Plan statistics: %s, %s total, %d rows", countCalls(plan.calls), formatMillis(plan.totalTime), plan.rows)
	if plan.calls > 0 {
		fmt.Fprintf(&b, ", %s mean", formatMillis(plan.totalTime/float64(plan.calls)))
	}
	if plan.allTime > 0 {
		fmt.Fprintf(&b, "; %s of the time of all recorded plans of this statement", formatShare(plan.totalTime/plan.allTime))
	}
	b.WriteString(".\n")
	b.WriteString("Plan text can hold literal values from one execution, such as the values compared in conditions.\n")
	if truncated {
		fmt.Fprintf(
			&b,
			"pg_stat_monitor keeps at most %d bytes of plan text. This plan reached that limit, so its last "+
				"lines are missing and the last node line may be cut.\n",
			explain.PgsmPlanTextLimit,
		)
	}
	fmt.Fprintf(&b, "Database: %s. Recorded role: %s.\n", orUnknown(stmt.database), orUnknown(stmt.roleName))
	fmt.Fprintf(&b, "\nStatement: %s", strmutil.TruncateText(stmt.text, maxQueryTextLength))
	return b.String()
}

// auroraCaptureContent says what the captured plan text holds: aurora_stat_plans.with_costs and with_analyze
// decide whether it has estimated costs, measurements of one execution, both or neither.
func auroraCaptureContent(rows []explain.Row) string {
	estimated := slices.ContainsFunc(rows, func(r explain.Row) bool { return r.Estimated })
	measured := slices.ContainsFunc(rows, func(r explain.Row) bool { return strings.HasPrefix(r.Details, "Actual: ") })
	switch {
	case estimated && measured:
		return "with estimated costs and the EXPLAIN ANALYZE measurements of one execution"
	case measured:
		return "with the EXPLAIN ANALYZE measurements of one execution and without costs, so the cost, row and " +
			"width columns are empty"
	case estimated:
		return "with estimated costs"
	default:
		return "without costs, so the cost, row and width columns are empty"
	}
}

// noRecordedPlanNote explains, after an automatic choice fell back to the estimated plan, why no recorded plan showed.
func (s queryPlanRequest) noRecordedPlanNote() string {
	if s.choice != planChoiceAuto || s.recorder.note == "" {
		return ""
	}
	if s.recorder.kind == noRecorder {
		return "\n\nNo recorded plan: " + s.recorder.note
	}
	return "\n\nNo recorded plan for this statement: " + s.recorder.note
}

// planSource names the plan history source of recorded plans.
func (r planRecorder) planSource() string {
	if r.kind == auroraRecorder {
		return PlanSourceAurora
	}
	return PlanSourcePgStatMonitor
}

// recordedPlanSnapshot is a recorded plan of a statement identity with the statistics of its executions.
type recordedPlanSnapshot struct {
	id        string
	activity  planActivity
	totalTime float64
	text      string
	hasText   bool
	textBytes int64
}

// identityPlansSQL groups the recorded plans of one statement identity ($3 database OID, $4 role OID, $5 query ID) by
// plan ID, over every view row of the identity. It reads the text of the plan IDs that are not in $6.
func (r planRecorder) identityPlansSQL() string {
	var group string
	switch r.kind {
	case pgStatMonitorRecorder:
		// Sum the newest bucket across all applications and clients of this statement.
		group = `SELECT b.planid::pg_catalog.text AS planid, pg_catalog.sum(b.calls)::pg_catalog.int8 AS calls,
    pg_catalog.sum(b.total_exec_time)::pg_catalog.float8 AS total_time, b.seen,
    (pg_catalog.sum(b.calls) FILTER (WHERE b.bucket_start_time = b.seen))::pg_catalog.int8 AS latest_calls,
    pg_catalog.max(b.query_plan) AS plan_text
  FROM (
    SELECT s.planid, s.calls, s.total_exec_time, s.query_plan, s.bucket_start_time,
      pg_catalog.max(s.bucket_start_time) OVER (PARTITION BY s.planid) AS seen
    FROM ` + r.view + ` s
    WHERE s.cmd_type <> 0 AND s.planid IS NOT NULL AND s.dbid = $3 AND s.userid = $4 AND s.queryid = $5` + r.topLevelFilter("s") + `
  ) b GROUP BY b.planid, b.seen`
	case auroraRecorder:
		group = `SELECT a.planid::pg_catalog.text AS planid, pg_catalog.sum(a.calls)::pg_catalog.int8 AS calls,
    pg_catalog.sum(a.total_exec_time)::pg_catalog.float8 AS total_time, pg_catalog.max(a.plan_captured_time) AS seen,
    NULL::pg_catalog.int8 AS latest_calls,
    pg_catalog.max(a.explain_plan) AS plan_text
  FROM pg_catalog.aurora_stat_plans(true) a
  WHERE a.plan_type::pg_catalog.text = ANY (ARRAY['estimate', 'actual']) AND a.dbid = $3 AND a.userid = $4
    AND a.queryid = $5` + r.topLevelFilter("a") + `
  GROUP BY a.planid`
	}
	return verifiedStatsReadSQL + `SELECT p.planid, p.calls, p.total_time, p.seen, p.latest_calls,
  CASE WHEN p.planid <> ALL ($6::pg_catalog.text[]) THEN p.plan_text END, pg_catalog.octet_length(p.plan_text), verified.ok
FROM verified LEFT JOIN (
  SELECT g.* FROM (` + group + `) g
  WHERE g.plan_text IS NOT NULL AND g.plan_text <> '` + insufficientPrivilegeText + `'
) p ON verified.ok
ORDER BY p.total_time DESC NULLS LAST, p.planid`
}

// readIdentityPlans returns the recorded plans of a statement identity ranked by total time, with the text of the
// plans whose IDs are not known.
func (s *statsViewReader) readIdentityPlans(
	ctx context.Context,
	id statementIdentity,
	known []string,
) ([]recordedPlanSnapshot, error) {
	if known == nil {
		known = []string{}
	}
	rows, err := s.tx.QueryContext(ctx, s.recorded.identityPlansSQL(), s.view.extensionOID, s.view.viewOID,
		id.databaseOID, id.roleOID, id.queryID, known)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var plans []recordedPlanSnapshot
	for rows.Next() {
		var planID, text sql.NullString
		var calls, latestCalls, textBytes sql.NullInt64
		var totalTime sql.NullFloat64
		var seen sql.NullTime
		var verified bool
		if err := rows.Scan(&planID, &calls, &totalTime, &seen, &latestCalls, &text, &textBytes, &verified); err != nil {
			return nil, err
		}
		if !verified {
			return nil, errStatsViewChanged
		}
		if !planID.Valid {
			continue
		}
		plans = append(plans, recordedPlanSnapshot{
			id:        planID.String,
			activity:  planActivity{calls: calls.Int64, latestCalls: latestCalls.Int64, seen: seen.Time},
			totalTime: totalTime.Float64,
			text:      strings.ToValidUTF8(text.String, "�"),
			hasText:   text.Valid,
			textBytes: textBytes.Int64,
		})
	}
	return plans, rows.Err()
}
