// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// providerPlan is one grouped row of a recorded plan read.
type providerPlan struct {
	id        string
	calls     int64
	totalTime float64
	rows      int64
	seen      time.Time
	text      string
	withText  bool // the read returns the full text: the top plan or the requested one
	allTime   float64
}

func recordedPlanRows(plans ...providerPlan) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"planid", "calls", "total_time", "rows", "seen", "first_line",
		"plan_text", "text_bytes", "all_time", "verified"})
	if len(plans) == 0 {
		return rows.AddRow(nil, nil, nil, nil, nil, nil, nil, nil, nil, true)
	}
	for _, p := range plans {
		var text driver.Value
		if p.withText {
			text = p.text
		}
		firstLine, _, _ := strings.Cut(p.text, "\n")
		rows.AddRow(
			p.id,
			p.calls,
			p.totalTime,
			p.rows,
			p.seen,
			firstLine,
			text,
			len(p.text),
			p.allTime,
			true,
		)
	}
	return rows
}

const (
	pgsmPlansPattern   = `FROM "public"\."pg_stat_monitor" s\s+WHERE s\.cmd_type <> 0 AND s\.planid IS NOT NULL AND pg_catalog\.json_build_array\(s\.dbid, s\.userid, s\.queryid, s\.toplevel, s\.application_name, s\.client_ip\)::pg_catalog\.text = \$3`
	auroraPlansPattern = `FROM pg_catalog\.aurora_stat_plans\(true\) a\s+WHERE a\.plan_type::pg_catalog\.text = ANY \(ARRAY\['estimate', 'actual'\]\) AND pg_catalog\.json_build_array\(a\.dbid, a\.userid, a\.queryid, a\.toplevel\)::pg_catalog\.text = \$3`
)

func (pt *planTest) expectRecordedPlans(sourcePattern, rowID, requested string) *sqlmock.ExpectedQuery {
	return pt.mock.ExpectQuery(planStatementReadVerificationPattern+`.*`+sourcePattern+`.*\) p ON verified\.ok AND \(p\.rank <= 500 OR p\.planid = \$4\)\s+ORDER BY p\.rank`).
		WithArgs(planProviderExtensionOID, planProviderViewOID, rowID, requested)
}

func (pt *planTest) expectPgsmListing(stmts ...providerStatement) {
	pt.expectPgsmProvider()
	pt.expectRankedRead(500).WillReturnRows(statementRows(stmts...)).RowsWillBeClosed()
}

func planOptionIDs(t *testing.T, resp *funcapi.FunctionResponse) (ids []string, defaults []string) {
	t.Helper()
	require.Len(t, resp.RequiredParams, 2)
	require.Equal(t, paramPlan, resp.RequiredParams[1].ID)
	for _, opt := range resp.RequiredParams[1].Options {
		ids = append(ids, opt.ID)
		if opt.Default {
			defaults = append(defaults, opt.ID)
		}
	}
	return ids, defaults
}

func TestFuncQueryPlan_RecordedPlansInfo(t *testing.T) {
	pt := newPlanTest(t, Config{})
	hidden := stmtHidden
	hidden.recordedPlans = 3
	refused := pgsmStatement("UPDATE orders SET status = $1 WHERE id = $2", 1)
	refused.rowID = `[16384, 10, -43, true, "app", "10.0.0.1"]`
	pt.expectPgsmListing(pgsmStatement("SELECT count(*) FROM orders WHERE customer = 700", 2), refused, hidden)
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})
	require.Equal(t, 200, resp.Status, resp.Message)

	ids, defaults := planOptionIDs(t, resp)
	assert.Equal(t, []string{planChoiceAuto, planChoiceGeneric}, ids)
	assert.Equal(t, []string{planChoiceAuto}, defaults)

	// A statement Netdata does not explain stays selectable for its recorded plans; hidden text hides them.
	options := selectorOptions(t, resp)
	require.Len(t, options, 3)
	assert.Equal(t, []bool{false, false, true}, []bool{options[0].Disabled, options[1].Disabled, options[2].Disabled})
	assert.Contains(t, options[1].Name,
		"UPDATE orders SET status = $1 WHERE id = $2 (recorded plans only; not explained: "+reasonModifiesData+")")
	assert.Contains(t, options[2].Name, reasonHiddenText)
	assert.Empty(t, pt.databases)
}

func TestFuncQueryPlan_RecordedPlans(t *testing.T) {
	indexOnly := readPlanFixture(t, "recorded_pgsm24_index_only.txt")
	subplan := readPlanFixture(t, "recorded_pgsm24_subplan.txt")
	stmt := pgsmStatement("SELECT count(*) FROM orders WHERE customer = 700", 2)
	update := pgsmStatement("UPDATE orders SET status = $1 WHERE id = $2", 1)
	roleDenied := pgsmStatement("SELECT count(*) FROM orders WHERE customer = 700", 1)
	roleDenied.roleDecision = "denied"
	onePlan := []providerPlan{{id: "7", calls: 1, totalTime: 1, text: indexOnly, withText: true, allTime: 1}}

	tests := map[string]struct {
		stmt      providerStatement
		args      []string
		requested string
		plans     []providerPlan
		status    int
		message   string
		wantRows  []explain.Row
		wantHelp  []string
		wantPlans []string // plan selector IDs
		default_  string
		explained bool
		// the reason the statement option's label gives for offering only recorded plans; it also disables generic
		recordedOnly string
	}{
		"auto shows the recorded plan with the most time": {
			stmt: stmt,
			plans: []providerPlan{
				{
					id:        "111",
					calls:     35,
					totalTime: 70,
					rows:      35,
					seen:      seenAt,
					text:      indexOnly,
					withText:  true,
					allTime:   100,
				},
				{id: "-222", calls: 5, totalTime: 30, rows: 5, seen: seenAt, text: subplan, allTime: 100},
			},
			status:   200,
			wantRows: explain.ParseText(indexOnly),
			wantHelp: []string{
				"Recorded plan 111 from pg_stat_monitor",
				"35 calls",
				"70% of the time",
				"without costs",
				"literal values",
			},
			wantPlans: []string{planChoiceAuto, planChoiceGeneric, "111", "-222"},
			default_:  planChoiceAuto,
		},
		"an explicit recorded plan": {
			stmt:      stmt,
			args:      []string{"plan:-222"},
			requested: "-222",
			plans: []providerPlan{
				{id: "111", calls: 35, totalTime: 70, text: indexOnly, withText: true, allTime: 100},
				{id: "-222", calls: 5, totalTime: 30, text: subplan, withText: true, allTime: 100},
			},
			status:    200,
			wantRows:  explain.ParseText(subplan),
			wantHelp:  []string{"Recorded plan -222 from pg_stat_monitor"},
			wantPlans: []string{planChoiceAuto, planChoiceGeneric, "111", "-222"},
			default_:  "-222",
		},
		"a recorded plan that is gone": {
			stmt:      stmt,
			args:      []string{"plan:333"},
			requested: "333",
			plans: []providerPlan{
				{id: "111", calls: 35, totalTime: 70, text: indexOnly, withText: true, allTime: 70},
			},
			status:  404,
			message: "plan 333 is not among the recorded plans of this statement in pg_stat_monitor",
		},
		"generic still lists the recorded plans": {
			stmt: stmt,
			args: []string{"plan:generic"},
			plans: []providerPlan{
				{id: "111", calls: 35, totalTime: 70, text: indexOnly, withText: true, allTime: 70},
			},
			status:    200,
			wantHelp:  []string{"Estimated generic plan"},
			wantPlans: []string{planChoiceAuto, planChoiceGeneric, "111"},
			default_:  planChoiceGeneric,
			explained: true,
		},
		"auto shows the recorded plan of a statement Netdata does not explain": {
			stmt:         update,
			recordedOnly: reasonModifiesData,
			plans:        onePlan,
			status:       200,
			wantRows:     explain.ParseText(indexOnly),
			wantHelp:     []string{"Recorded plan 7"},
			wantPlans:    []string{planChoiceAuto, planChoiceGeneric, "7"},
			default_:     planChoiceAuto,
		},
		"auto shows the recorded plan of a statement whose role Netdata cannot assume": {
			stmt:         roleDenied,
			recordedOnly: reasonRoleCannotAssume,
			plans:        onePlan,
			status:       200,
			wantRows:     explain.ParseText(indexOnly),
			wantHelp:     []string{"Recorded plan 7"},
			wantPlans:    []string{planChoiceAuto, planChoiceGeneric, "7"},
			default_:     planChoiceAuto,
		},
		"generic for a statement Netdata does not explain": {
			stmt:    update,
			args:    []string{"statement:" + update.rowID, "plan:generic"},
			plans:   onePlan,
			status:  400,
			message: "Choose a recorded plan instead",
		},
		"auto explains when the recorded plans are gone": {
			stmt:   stmt,
			status: 200,
			wantHelp: []string{
				"Estimated generic plan",
				"No recorded plan for this statement: pg_stat_monitor records plans only for SELECT",
			},
			wantPlans: []string{planChoiceAuto, planChoiceGeneric},
			default_:  planChoiceAuto,
			explained: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectPgsmListing(tc.stmt)
			pt.expectRecordedPlans(pgsmPlansPattern, tc.stmt.rowID, tc.requested).
				WillReturnRows(recordedPlanRows(tc.plans...))
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{
				Args: tc.args,
			})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			if tc.status != 200 {
				assert.Contains(t, resp.Message, tc.message)
				assert.Empty(t, pt.databases)
				return
			}
			for _, want := range tc.wantHelp {
				assert.Contains(t, resp.Help, want)
			}
			ids, defaults := planOptionIDs(t, resp)
			assert.Equal(t, tc.wantPlans, ids)
			assert.Equal(t, []string{tc.default_}, defaults)
			statements := selectorOptions(t, resp)
			require.Len(t, statements, 1)
			assert.False(t, statements[0].Disabled)
			assert.True(t, statements[0].Default)
			generic := resp.RequiredParams[1].Options[1]
			if tc.recordedOnly != "" {
				suffix := "(recorded plans only; not explained: " + tc.recordedOnly + ")"
				assert.True(t, strings.HasSuffix(statements[0].Name, suffix), statements[0].Name)
				assert.Equal(t, funcapi.ParamOption{
					ID:       planChoiceGeneric,
					Name:     "Estimated generic plan (not explained: " + tc.recordedOnly + ")",
					Disabled: true,
				}, generic)
			} else {
				assert.NotContains(t, statements[0].Name, "recorded plans only")
				assert.False(t, generic.Disabled)
			}
			if tc.explained {
				assert.Equal(t, []string{"shop"}, pt.databases)
				return
			}
			assert.Empty(t, pt.databases, "a recorded plan needs no plan connection")
			assert.Equal(t, planData(tc.wantRows), resp.Data)
		})
	}
}

// An automatically selected statement is the selector default, even when a higher-ranked statement stays
// selectable for its recorded plans.
func TestFuncQueryPlan_AutoSelectedStatementIsDefault(t *testing.T) {
	update := pgsmStatement("UPDATE orders SET status = $1 WHERE id = $2", 1)
	update.rowID = `[16384, 10, -43, true, "app", "10.0.0.1"]`
	read := pgsmStatement("SELECT count(*) FROM orders WHERE customer = 700", 0)

	pt := newPlanTest(t, Config{})
	pt.expectPgsmListing(update, read)
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{
		Args: []string{"plan:generic"},
	})
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, []string{"shop"}, pt.databases)

	options := selectorOptions(t, resp)
	require.Len(t, options, 2)
	var defaults []string
	for _, opt := range options {
		if opt.Default {
			defaults = append(defaults, opt.ID)
		}
	}
	assert.Equal(t, []string{statementOptionID(read.rowID)}, defaults)
	assert.False(t, options[0].Disabled, "the higher-ranked statement stays selectable for its recorded plans")
}

func TestFuncQueryPlan_RecordedPlanCut(t *testing.T) {
	cut := readPlanFixture(t, "recorded_pgsm24_cut.txt")
	stmt := pgsmStatement("SELECT count(*) FROM orders a JOIN orders b ON b.id = a.id", 1)
	pt := newPlanTest(t, Config{})
	pt.expectPgsmListing(stmt)
	pt.expectRecordedPlans(pgsmPlansPattern, stmt.rowID, "").
		WillReturnRows(recordedPlanRows(providerPlan{
			id:        "9",
			calls:     1,
			totalTime: 2,
			text:      cut,
			withText:  true,
			allTime:   2,
		}))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 200, resp.Status, resp.Message)

	rows := explain.ParseText(cut)
	marker := explain.Row{
		ID:      len(rows) + 1,
		Node:    "(plan cut: pg_stat_monitor keeps at most 1023 bytes of plan text)",
		Details: "The rest of the recorded plan is missing.",
	}
	assert.Equal(t, planData(append(rows, marker)), resp.Data)
	assert.Contains(t, resp.Help, "This plan reached that limit")
}

func TestFuncQueryPlan_AuroraRecordedPlans(t *testing.T) {
	costs := readPlanFixture(t, "recorded_costs.txt")
	stmt := shopStatement(
		`[16384, 10, -5471422286312252535, true]`,
		"UPDATE pgbench_branches SET bbalance = bbalance + $1 WHERE bid = $2",
	)
	stmt.recordedPlans = 2
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectVerifiedView(pgssSource, pgssColumns111)
	pt.expectAuroraPlans(&auroraPlans{
		canExecute: true,
		setting:    "on",
		columns:    auroraPlanFunctionColumns,
	})
	pt.mock.ExpectQuery(planStatementReadVerificationPattern+
		`.*aurora_plans AS MATERIALIZED \(\s+SELECT pg_catalog\.json_build_array\(a\.dbid, a\.userid, a\.queryid, a\.toplevel\)::pg_catalog\.text AS "rowId", pg_catalog\.count\(DISTINCT a\.planid\) AS n\s+FROM pg_catalog\.aurora_stat_plans\(false\) a`+
		`.*COALESCE\(ap\.n, 0\),\s+s\."statementDBID", s\."queryID" FROM verified LEFT JOIN .*ORDER BY q\."totalTime" DESC NULLS LAST\s+LIMIT 500\b`+
		`.* ON verified\.ok LEFT JOIN monitor m ON true LEFT JOIN aurora_plans ap ON ap\."rowId" = s\."rowId"`).
		WithArgs(planProviderExtensionOID, planProviderViewOID).
		WillReturnRows(statementRows(stmt)).RowsWillBeClosed()
	pt.expectRecordedPlans(auroraPlansPattern, stmt.rowID, "").WillReturnRows(recordedPlanRows(
		providerPlan{
			id:        "1602979607",
			calls:     1532632,
			totalTime: 3209846,
			seen:      seenAt,
			text:      costs,
			withText:  true,
			allTime:   3333924,
		},
		providerPlan{
			id:        "-2054628807",
			calls:     61365,
			totalTime: 124078,
			seen:      seenAt,
			text:      costs,
			allTime:   3333924,
		},
	))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{
		Args: []string{"statement:" + stmt.rowID},
	})
	require.Equal(t, 200, resp.Status, resp.Message)

	assert.Equal(t, planData(explain.ParseText(costs)), resp.Data)
	assert.Contains(t, resp.Help, "Recorded plan 1602979607 from Aurora PostgreSQL (aurora_stat_plans)")
	assert.Contains(t, resp.Help, "Aurora normalizes the statement text, but the plan text keeps the literal values")
	ids, defaults := planOptionIDs(t, resp)
	assert.Equal(t, []string{planChoiceAuto, planChoiceGeneric, "1602979607", "-2054628807"}, ids)
	assert.Equal(t, []string{planChoiceAuto}, defaults)
	assert.Equal(
		t,
		"Plan -2054628807: Update on p3_orders · 61365 calls · 2.02 ms mean · 4% of recorded time · captured 2026-12-04 10:20 UTC",
		resp.RequiredParams[1].Options[3].Name,
	)
	assert.Empty(t, pt.databases)
}

// aurora_stat_plans.with_costs and with_analyze decide what Aurora captures.
func TestAuroraCaptureContent(t *testing.T) {
	const noCostColumns = ", so the cost, row and width columns are empty"
	tests := map[string]struct {
		text string
		want string
	}{
		"costs": {
			text: readPlanFixture(t, "recorded_costs.txt"),
			want: "with estimated costs",
		},
		"costs and measurements": {
			text: readPlanFixture(t, "recorded_analyze.txt"),
			want: "with estimated costs and the EXPLAIN ANALYZE measurements of one execution",
		},
		"measurements without costs": {
			text: "Seq Scan on t (actual rows=5 loops=1)\n",
			want: "with the EXPLAIN ANALYZE measurements of one execution and without costs" + noCostColumns,
		},
		"neither": {
			text: "Seq Scan on t\n",
			want: "without costs" + noCostColumns,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, auroraCaptureContent(explain.ParseText(tc.text)))
		})
	}
}

func TestFuncQueryPlan_AuroraPlansUnavailable(t *testing.T) {
	tests := map[string]struct {
		fn   *auroraPlans
		note string
	}{
		"plain PostgreSQL": {
			note: "No recorded plan: pg_stat_statements does not record plans",
		},
		"plan IDs off": {
			fn: &auroraPlans{
				canExecute: true,
				setting:    "off",
				columns:    auroraPlanFunctionColumns,
			},
			note: "No recorded plan: Aurora PostgreSQL records plans in aurora_stat_plans while aurora_compute_plan_id is on. It is off on this server.",
		},
		"no execute privilege": {
			fn: &auroraPlans{
				canExecute: false,
				setting:    "on",
				columns:    auroraPlanFunctionColumns,
			},
			note: "cannot execute pg_catalog.aurora_stat_plans",
		},
		"missing columns": {
			fn: &auroraPlans{
				canExecute: true,
				setting:    "on",
				columns:    []string{"userid", "dbid", "queryid", "toplevel", "planid"},
			},
			note: "pg_catalog.aurora_stat_plans lacks the columns explain_plan, plan_type, plan_captured_time, calls, total_exec_time, rows",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedView(pgssSource, pgssColumns111)
			pt.expectAuroraPlans(tc.fn)
			pt.expectRankedRead(500).WillReturnRows(statementRows(stmtJoin)).RowsWillBeClosed()
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Contains(t, resp.Help, tc.note)
			assert.Equal(t, []string{"shop"}, pt.databases)
		})
	}
}

func TestParsePlanChoice(t *testing.T) {
	tests := map[string]struct {
		args    []string
		want    string
		wantErr bool
	}{
		"omitted":           {want: planChoiceAuto},
		"auto":              {args: []string{"plan:auto"}, want: planChoiceAuto},
		"generic":           {args: []string{"plan:generic"}, want: planChoiceGeneric},
		"negative plan ID":  {args: []string{"plan:-2054628807"}, want: "-2054628807"},
		"leading zero":      {args: []string{"plan:007"}, wantErr: true},
		"empty":             {args: []string{"plan:"}, wantErr: true},
		"not a number":      {args: []string{"plan:latest"}, wantErr: true},
		"beyond int64":      {args: []string{"plan:9223372036854775808"}, wantErr: true},
		"explicit positive": {args: []string{"plan:+5"}, wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			params, err := funcapi.ParseRawParams(funcapi.RawMethodRequest{
				Args: tc.args,
			})
			require.NoError(t, err)
			got, err := parsePlanChoice(params)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestFuncQueryPlan_InvalidPlanChoice(t *testing.T) {
	pt := newPlanTest(t, Config{})

	resp := pt.handle(funcapi.RawMethodRequest{
		Args: []string{"plan:latest"},
	})
	require.Equal(t, 400, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "invalid plan")
	assert.Zero(t, pt.db.Stats().InUse)
}

func TestRecordedPlanLabel(t *testing.T) {
	tests := map[string]struct {
		plan recordedPlanSummary
		kind recordedPlanKind
		want string
	}{
		"pg_stat_monitor plan": {
			plan: recordedPlanSummary{
				id:        "-42",
				calls:     35,
				totalTime: 7,
				seen:      seenAt,
				firstLine: "Index Only Scan using p3_orders_customer on p3_orders",
				allTime:   10,
			},
			kind: pgStatMonitorRecorder,
			want: "Plan -42: Index Only Scan using p3_orders_customer on p3_orders · 35 calls · 0.200 ms mean · " +
				"70% of recorded time · latest bucket started 2026-12-04 10:20 UTC",
		},
		"Aurora plan with one call and a small share": {
			plan: recordedPlanSummary{
				id:        "7",
				calls:     1,
				totalTime: 0.5,
				seen:      seenAt,
				firstLine: "Update on p3_orders  (cost=0.29..8.47 rows=0 width=0)",
				allTime:   100,
			},
			kind: auroraRecorder,
			want: "Plan 7: Update on p3_orders · 1 call · 0.500 ms mean · <1% of recorded time · captured 2026-12-04 10:20 UTC",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.plan.label(tc.kind))
		})
	}
}

// A statement chosen for its recorded plans may carry only a preview of its text. When those plans are gone, auto
// explains it only after checking its complete text.
func TestFuncQueryPlan_RecordedPlansGonePreview(t *testing.T) {
	prefix := "SELECT count(*) FROM orders WHERE customer = $1 AND "
	tests := map[string]struct {
		fullText string
		status   int
		message  string
	}{
		"complete text is explained": {
			fullText: prefix + "status = $2",
			status:   200,
		},
		"complete text Netdata does not explain": {
			fullText: prefix + "status = $2 FOR SHARE",
			status:   404,
			message:  "the recorded plans of this statement are no longer in pg_stat_monitor",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			preview := pgsmStatement(prefix, 1)
			preview.previewOnly = new(true)
			full := pgsmStatement(tc.fullText, 0)

			pt := newPlanTest(t, Config{})
			pt.expectPgsmListing(preview)
			pt.expectRecordedPlans(pgsmPlansPattern, preview.rowID, "").WillReturnRows(recordedPlanRows())
			pt.expectFullRead(preview.rowID).WillReturnRows(statementRows(full))
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			if tc.status != 200 {
				assert.Contains(t, resp.Message, tc.message)
				assert.Empty(t, pt.databases)
				return
			}
			assert.Contains(t, resp.Help, "No recorded plan for this statement")
			assert.Equal(t, []string{"shop"}, pt.databases)
		})
	}
}

// A server whose statistics view records no plans answers a plan ID with its own reason, not another recorder's name.
func TestFuncQueryPlan_PlanIDWithoutRecorder(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectStatements(stmtJoin)

	resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:" + stmtJoin.rowID, "plan:123"}})
	require.Equal(t, 404, resp.Status, resp.Message)
	assert.Equal(t, "plan 123 is not available: this server records no plans. "+pgssPlansNote+" Choose auto or generic.",
		resp.Message)
	assert.Empty(t, pt.databases)
}
