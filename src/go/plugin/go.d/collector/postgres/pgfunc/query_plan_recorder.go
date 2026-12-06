// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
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

// textCut reports whether the recorder cut a plan text of textBytes bytes: pg_stat_monitor keeps at most
// explain.PgsmPlanTextLimit bytes.
func (r planRecorder) textCut(textBytes int64) bool {
	return r.kind == pgStatMonitorRecorder && textBytes >= explain.PgsmPlanTextLimit
}

// fingerprint returns the fingerprint of a recorded plan text of textBytes bytes, "" when no node is complete, and
// whether the recorder cut the text. A pg_stat_monitor fingerprint covers the part of the text explain.
// PgsmFingerprintText selects.
func (r planRecorder) fingerprint(text string, textBytes int64) (fingerprint string, cut bool) {
	cut = r.textCut(textBytes)
	if r.kind == pgStatMonitorRecorder {
		text = explain.PgsmFingerprintText(text, cut)
	}
	return explain.Fingerprint(explain.ParseText(text)), cut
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
	viewCols map[string]bool,
) (planRecorder, error) {
	if src.name == extPgStatMonitor {
		if missing := missingColumns(viewCols, pgsmPlanColumns); len(missing) > 0 {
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
	if missing := missingColumns(columns, append(identityKeys(viewCols), auroraPlanColumns...)); len(missing) > 0 {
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

// name names the recorder in messages about its recorded plans; a server without a recorder has none.
func (r planRecorder) name() string {
	switch r.kind {
	case pgStatMonitorRecorder:
		return "pg_stat_monitor"
	case auroraRecorder:
		return "Aurora PostgreSQL (aurora_stat_plans)"
	default:
		return ""
	}
}

// planSource names the plan history source of recorded plans.
func (r planRecorder) planSource() string {
	if r.kind == auroraRecorder {
		return PlanSourceAurora
	}
	return PlanSourcePgStatMonitor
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

// Filters the recorded-plan reads share, so that the plan count, a statement's plans and an identity's plans agree on
// which plans count.
const (
	// auroraPlanTypeFilter keeps the Aurora plan types Query Plan reads.
	auroraPlanTypeFilter = `a.plan_type::pg_catalog.text = ANY (ARRAY['estimate', 'actual'])`
	// pgsmPlanRowFilter keeps the pg_stat_monitor rows of commands with a plan ID. readTextProvenance excludes the
	// same cmd_type 0 diagnostic rows from the listing.
	pgsmPlanRowFilter = `s.cmd_type <> 0 AND s.planid IS NOT NULL`
	// planTextFilter drops grouped plans without text or with text the monitoring user cannot see.
	planTextFilter = `g.plan_text IS NOT NULL AND g.plan_text <> '` + insufficientPrivilegeText + `'`
)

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
  WHERE ` + auroraPlanTypeFilter + r.topLevelFilter("a") + `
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
  WHERE ` + pgsmPlanRowFilter + ` AND ` + rowIDSQL(r.keys, "s.") + ` = $3
  GROUP BY s.planid`
	case auroraRecorder:
		group = `SELECT a.planid::pg_catalog.text AS planid, pg_catalog.sum(a.calls)::pg_catalog.int8 AS calls,
    pg_catalog.sum(a.total_exec_time)::pg_catalog.float8 AS total_time, pg_catalog.sum(a.rows)::pg_catalog.int8 AS rows,
    pg_catalog.max(a.plan_captured_time) AS seen, pg_catalog.max(a.explain_plan) AS plan_text
  FROM pg_catalog.aurora_stat_plans(true) a
  WHERE ` + auroraPlanTypeFilter + ` AND ` + rowIDSQL(r.keys, "a.") + ` = $3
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
  WHERE ` + planTextFilter + `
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
    WHERE ` + pgsmPlanRowFilter + ` AND s.dbid = $3 AND s.userid = $4 AND s.queryid = $5` + r.topLevelFilter("s") + `
  ) b GROUP BY b.planid, b.seen`
	case auroraRecorder:
		group = `SELECT a.planid::pg_catalog.text AS planid, pg_catalog.sum(a.calls)::pg_catalog.int8 AS calls,
    pg_catalog.sum(a.total_exec_time)::pg_catalog.float8 AS total_time, pg_catalog.max(a.plan_captured_time) AS seen,
    NULL::pg_catalog.int8 AS latest_calls,
    pg_catalog.max(a.explain_plan) AS plan_text
  FROM pg_catalog.aurora_stat_plans(true) a
  WHERE ` + auroraPlanTypeFilter + ` AND a.dbid = $3 AND a.userid = $4
    AND a.queryid = $5` + r.topLevelFilter("a") + `
  GROUP BY a.planid`
	}
	return verifiedStatsReadSQL + `SELECT p.planid, p.calls, p.total_time, p.seen, p.latest_calls,
  CASE WHEN p.planid <> ALL ($6::pg_catalog.text[]) THEN p.plan_text END, pg_catalog.octet_length(p.plan_text), verified.ok
FROM verified LEFT JOIN (
  SELECT g.* FROM (` + group + `) g
  WHERE ` + planTextFilter + `
) p ON verified.ok
ORDER BY p.total_time DESC NULLS LAST, p.planid`
}

// readIdentityPlans returns the recorded plans of a statement identity ranked by total time, with the text of the
// plans whose IDs are not known.
func (s *statsViewReader) readIdentityPlans(
	ctx context.Context,
	id CaptureStatement,
	known []string,
) ([]recordedPlanSnapshot, error) {
	if known == nil {
		known = []string{}
	}
	rows, err := s.tx.QueryContext(ctx, s.recorded.identityPlansSQL(), s.view.extensionOID, s.view.viewOID,
		id.DatabaseOID, id.RoleOID, id.QueryID, known)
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
