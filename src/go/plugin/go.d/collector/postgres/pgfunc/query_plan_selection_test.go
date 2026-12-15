// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncQueryPlan_Info(t *testing.T) {
	// The listed statements take 1000 ms in all.
	hidden := withTime(stmtHidden, 4, 400)
	update := withTime(stmtUpdate, 100, 300)
	join := withTime(stmtJoin, 200, 200)
	denied := withTime(shopStatement(`[16384, 12, "3", true]`, "SELECT * FROM orders WHERE id = $1"), 50000, 50)
	denied.roleName, denied.roleOID, denied.roleDecision = new("report"), new(12), "denied"
	noDB := withTime(stmtNoDB, 1, 30)
	utility := withTime(stmtUtility, 1, 20)

	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectStatements(hidden, update, join, denied, noDB, utility)

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
		Args: []string{"statement:"},
	})
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Nil(t, resp.Data)
	assert.Empty(t, pt.databases, "an info request opens no plan connection")
	assert.Zero(t, pt.db.Stats().InUse, "an info request returns the pool connection")

	// The data change, the statement of a dropped database and the utility statement can never show a plan.
	joinLabel := "SELECT c.region, count(*), sum(o.total) FROM orders o JOIN customers c ON c.id = o.customer_id " +
		"WHERE o.status = $1 AND o.customer_id > $2 GROUP BY c.region O... · 20% of time · 1.00 ms mean · shop · app"
	assert.Equal(t, []funcapi.ParamOption{
		{
			ID:       statementOptionID(hidden.rowID),
			Name:     "text hidden · 40% of time · 100 ms mean · shop · other (grant the monitoring user pg_read_all_stats)",
			Disabled: true,
		},
		{ID: statementOptionID(join.rowID), Name: joinLabel},
		{
			ID: statementOptionID(denied.rowID),
			Name: "SELECT * FROM orders WHERE id = $1 · 5% of time · 0.001 ms mean · shop · report " +
				"(not explained: needs plan_all_statements)",
			Disabled: true,
		},
	}, selectorOptions(t, resp))
}

func withTime(stmt providerStatement, calls int64, totalTime float64) providerStatement {
	stmt.calls, stmt.totalTime = calls, totalTime
	return stmt
}

// The automatic choice skips Netdata's own statements while another statement has a plan to show.
func TestFuncQueryPlan_AutomaticSelectionSkipsOwnStatements(t *testing.T) {
	own := stmtJoin
	own.own = true
	other := shopStatement(`[16384, 10, "11", true]`, "SELECT count(*) FROM orders")
	tests := map[string]struct {
		listed []providerStatement
		want   providerStatement
	}{
		"another statement has a plan":  {listed: []providerStatement{own, stmtUpdate, other}, want: other},
		"only an own statement has one": {listed: []providerStatement{own, stmtUpdate}, want: own},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatements(tc.listed...)

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " +
				strings.TrimSuffix(*tc.want.text, ";")})
			var defaults []string
			for _, opt := range selectorOptions(t, resp) {
				if opt.Default {
					defaults = append(defaults, opt.ID)
				}
			}
			assert.Equal(t, []string{statementOptionID(tc.want.rowID)}, defaults)
		})
	}
}

func TestFuncQueryPlan_SelectStatement(t *testing.T) {
	joinID := statementOptionID(stmtJoin.rowID)
	missingRole := shopStatement(`[5, 0, "0", true]`, "SELECT 0")
	missingRole.roleDecision = "missing"
	missingRole.roleOID = new(0)
	tests := map[string]struct {
		req        funcapi.RawMethodRequest
		lookup     providerStatement // empty row ID when no result is expected
		lookupNone bool              // the lookup finds nothing
		wantStatus int
		wantMsg    string // a part of the error message
	}{
		"empty selections object omits the statement": {
			req:        funcapi.RawMethodRequest{Payload: []byte(`{"selections":{}}`)},
			wantStatus: 200,
		},
		"null selections envelope omits the statement": {
			req:        funcapi.RawMethodRequest{Payload: []byte(`{"selections":null}`)},
			wantStatus: 200,
		},
		"option ID as an argument": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + joinID},
			},
			wantStatus: 200,
		},
		"statement no longer in the view": {
			req: funcapi.RawMethodRequest{
				Args:    []string{"statement=" + statementOptionID(`[5, 10, "1", true]`)},
				Payload: []byte(`{"selections":{"statement":["` + joinID + `"]}}`),
			},
			lookupNone: true,
			wantStatus: 404,
			wantMsg:    "no longer in pg_stat_statements",
		},
		"statement Netdata does not explain": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(stmtUpdate.rowID)},
			},
			wantStatus: 400,
			wantMsg:    reasonModifiesData,
		},
		"statement text is hidden": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(stmtHidden.rowID)},
			},
			wantStatus: 400,
			wantMsg:    reasonHiddenText,
		},
		"statement database no longer exists": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(stmtNoDB.rowID)},
			},
			wantStatus: 400,
			wantMsg:    reasonNoDatabase,
		},
		"statement has no recorded role OID": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(`[5, 0, "0", true]`)},
			},
			lookup:     missingRole,
			wantStatus: 400,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatementList(stmtUpdate, stmtJoin, stmtHidden, stmtNoDB)
			switch {
			case tc.lookup.rowID != "":
				pt.expectFullRead(tc.lookup.rowID).
					WillReturnRows(statementRows(tc.lookup)).RowsWillBeClosed()
			case tc.lookupNone:
				pt.expectFullRead(`[5, 10, "1", true]`).WillReturnRows(statementRows())
			}

			pt.mock.ExpectRollback()

			resp := pt.handle(tc.req)
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Zero(t, pt.db.Stats().InUse)
			if tc.wantStatus == 200 {
				// The data change and the statement of a dropped database can never show a plan.
				assert.Len(t, selectorOptions(t, resp), 2)
				assert.Equal(t, []int{0}, pt.poolInUse, "the listing transaction releases its connection before the target dial")
			} else {
				assert.Empty(t, resp.RequiredParams)
				assert.Empty(t, pt.databases)
				assert.Empty(t, pt.conn.calls)
			}
		})
	}
}

func TestFuncQueryPlan_RefreshDisplayedStatement(t *testing.T) {
	var cfg Config
	cfg.Functions.TopQueries.Limit = 2
	pt := newPlanTest(t, cfg)
	const rawID = `[16384, 10, "1", true]`
	const subject = "SELECT * FROM orders"
	a := shopStatement(rawID, subject)
	a.roleDecision = "denied"
	b := shopStatement("[2]", "SELECT * FROM customers")
	c := shopStatement("[3]", "SELECT * FROM suppliers")
	rank := func(first, second providerStatement) {
		pt.expectVersion("170002")
		pt.expectVerifiedProvider(pgssSource, pgssColumns111)
		pt.expectRankedRead(2).WillReturnRows(statementRows(first, second))
	}
	selectID := func(id string) *funcapi.FunctionResponse {
		return pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:" + id}})
	}

	rank(a, b)
	pt.mock.ExpectRollback()
	resp := selectID(statementOptionID(rawID))
	require.Equal(t, 200, resp.Status, resp.Message)
	displayed := funcapi.ParamOption{ID: statementOptionID(rawID), Name: subject + " · shop · app", Default: true}
	customers := funcapi.ParamOption{ID: statementOptionID("[2]"), Name: "SELECT * FROM customers · shop · app"}
	options := selectorOptions(t, resp)
	require.Equal(t, []funcapi.ParamOption{displayed, customers}, options)
	activeID := options[0].ID

	// The dashboard sends its current option ID on each refresh, even as the ranking changes.
	suppliers := funcapi.ParamOption{ID: statementOptionID("[3]"), Name: "SELECT * FROM suppliers · shop · app"}
	for range 2 {
		rank(b, c)
		pt.expectFullRead(rawID).WillReturnRows(statementRows(a))
		pt.mock.ExpectRollback()
		resp = selectID(activeID)
		require.Equal(t, 200, resp.Status, resp.Message)
		require.Contains(t, resp.Help, "Statement: "+subject)
		require.Contains(t, pt.conn.calls, planCall{kind: "simple", sql: "EXPLAIN (GENERIC_PLAN, FORMAT JSON, VERBOSE, SETTINGS) " + subject})
		options = selectorOptions(t, resp)
		require.Equal(t, []funcapi.ParamOption{customers, suppliers, displayed}, options)
		activeID = options[2].ID
	}

	rank(b, c)
	pt.mock.ExpectRollback()
	info := pt.handle(funcapi.RawMethodRequest{Info: true, Args: []string{"statement:" + activeID}})
	require.Equal(t, 200, info.Status, info.Message)
	assert.Equal(t, []funcapi.ParamOption{customers, suppliers}, selectorOptions(t, info))

	rank(b, c)
	pt.expectFullRead(rawID).WillReturnRows(statementRows())
	pt.mock.ExpectRollback()
	resp = selectID(activeID)
	require.Equal(t, 404, resp.Status, resp.Message)
	assert.Empty(t, resp.RequiredParams)
	assert.Len(t, pt.databases, 3, "eviction opens no target connection")
}

func TestFuncQueryPlan_InvalidSelectionBeforeListing(t *testing.T) {
	tests := map[string]funcapi.RawMethodRequest{
		"null":                {Payload: []byte(`{"statement":null}`)},
		"null selection":      {Payload: []byte(`{"selections":{"statement":[null]}}`)},
		"blank":               {Payload: []byte(`{"statement":""}`)},
		"whitespace":          {Payload: []byte(`{"statement":"  "}`)},
		"blank selection":     {Payload: []byte(`{"selections":{"statement":[""]}}`)},
		"empty selection":     {Payload: []byte(`{"selections":{"statement":[]}}`)},
		"multiple selections": {Payload: []byte(`{"selections":{"statement":["[1]","[2]"]}}`)},
		"non-string":          {Payload: []byte(`{"statement":1}`)},
		"empty argument":      {Args: []string{"statement:"}},
		"empty equals argument overrides payload": {
			Args: []string{"statement="}, Payload: []byte(`{"selections":{"statement":["[1]"]}}`),
		},
		"equals argument containing colon": {Args: []string{"__job:primary", "statement=bad:id"}},
		"invalid base64":                   {Args: []string{"statement:not*base64"}},
		"decoded ID is not valid JSON":     {Args: []string{"statement:" + statementOptionID("[broken")}},
		"raw Row ID argument":              {Args: []string{"statement:[1]"}},
		"raw Row ID payload":               {Payload: []byte(`{"selections":{"statement":["[16384, 10, \"-42\", true]"]}}`)},
		"decoded ID is not an array":       {Args: []string{"statement:" + statementOptionID("not an array")}},
	}
	for name, req := range tests {
		t.Run(name, func(t *testing.T) {
			db := &planConnectionAttempts{}
			r := NewRouter(db, Config{})
			req.Method = queryPlanMethodID
			resp := r.HandleRaw(t.Context(), req)
			assert.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "statement")
			assert.Zero(t, db.listing)
			assert.Zero(t, db.target)
		})
	}
}

func TestFuncQueryPlan_LongStatementPreview(t *testing.T) {
	id := `[5, 10, "301", true]`
	// The first result contains only the prefix returned by the listing query.
	prefix := "SELECT " + strings.Repeat(" ", maxQueryTextLength-len("SELECT "))
	for _, tc := range []struct {
		name, suffix string
		info, auto   bool
		negativeRole bool
		wantStatus   int
	}{
		{name: "info does not fetch full text", info: true, wantStatus: 200},
		{name: "selected candidate uses whole query", suffix: "id FROM orders", wantStatus: 200},
		{name: "negative role preview checks the full statement", negativeRole: true, suffix: "id FROM orders", wantStatus: 200},
		{name: "locking suffix refuses before target dial", suffix: "id FROM orders FOR SHARE", wantStatus: 400},
		{name: "negative role preview with row locking in full text", negativeRole: true, suffix: "id FROM orders FOR SHARE", wantStatus: 400},
		{name: "automatic selection skips a refused candidate", auto: true, suffix: "id FROM orders FOR SHARE", wantStatus: 200},
		{name: "automatic selection skips an evicted candidate", auto: true, wantStatus: 200},
		{name: "candidate evicted before selection", wantStatus: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			decision := "allowed"
			if tc.negativeRole {
				decision = "denied"
			}
			preview := shopStatement(id, prefix)
			preview.roleDecision = decision
			preview.previewOnly = new(true)
			pt.expectRankedRead(500).WillReturnRows(statementRows(preview, stmtJoin))
			req := funcapi.RawMethodRequest{Info: tc.info}
			if !tc.info {
				full := statementRows()
				if tc.suffix != "" {
					statement := shopStatement(id, prefix+tc.suffix)
					statement.roleDecision = decision
					full = statementRows(statement)
				}
				pt.expectFullRead(id).WillReturnRows(full)
				if !tc.auto {
					req.Args = []string{"statement:" + statementOptionID(id)}
				}
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(req)
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			switch {
			case tc.info:
				opt := selectorOptions(t, resp)[0]
				// A preview shows its text, here only the command, not the Row ID.
				assert.Equal(t, funcapi.ParamOption{ID: statementOptionID(id), Name: "SELECT · shop · app"}, opt)
				assert.Empty(t, pt.databases)
			case tc.wantStatus != 200:
				assert.Empty(t, pt.databases)
				if strings.HasSuffix(tc.suffix, "FOR SHARE") {
					assert.Contains(t, resp.Message, reasonLocksRows)
				}
			default:
				expectedText := prefix + tc.suffix
				if tc.auto {
					expectedText = strings.TrimSuffix(*stmtJoin.text, ";")
					// The candidate found gone or locking rows can never show a plan and leaves the selector.
					options := resp.RequiredParams[0].RequiredParam()["options"].([]map[string]any)
					require.Len(t, options, 1)
					assert.Equal(t, statementOptionID(stmtJoin.rowID), options[0]["id"])
					assert.Equal(t, true, options[0]["defaultSelected"])
				} else {
					assert.Equal(t, funcapi.ParamOption{
						ID: statementOptionID(id), Name: "SELECT ... · shop · app", Default: true,
					}, selectorOptions(t, resp)[0])
				}
				assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " + expectedText})
			}
		})
	}
}

// TestFuncQueryPlan_SelectorSharesFromListing checks that a selector label's share of time divides the counters of
// the ranked listing by the listed total, including for a statement whose complete text a later lookup returned with
// counters that advanced since. A requested statement outside the listing has no share of the listed time.
func TestFuncQueryPlan_SelectorSharesFromListing(t *testing.T) {
	id := `[5, 10, "301", true]`
	prefix := "SELECT " + strings.Repeat(" ", maxQueryTextLength-len("SELECT "))
	tests := map[string]struct {
		auto     bool
		unlisted bool
		want     []string
	}{
		"automatic selection": {
			auto: true,
			want: []string{"75% of time · 30.00 ms mean", "25% of time · 2.00 ms mean"},
		},
		"requested statement": {
			want: []string{"75% of time · 30.00 ms mean", "25% of time · 2.00 ms mean"},
		},
		"requested statement outside the listing": {
			unlisted: true,
			want:     []string{"100% of time · 2.00 ms mean", "40.00 ms mean"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			preview := shopStatement(id, prefix)
			preview.previewOnly = new(true)
			preview.calls, preview.totalTime = 10, 300
			join := stmtJoin
			join.calls, join.totalTime = 50, 100
			if tc.unlisted {
				pt.expectRankedRead(500).WillReturnRows(statementRows(join))
			} else {
				pt.expectRankedRead(500).WillReturnRows(statementRows(preview, join))
			}
			// The lookup runs after the listing, when the statement has run more.
			full := shopStatement(id, prefix+"id FROM orders")
			full.calls, full.totalTime = 30, 1200
			pt.expectFullRead(id).WillReturnRows(statementRows(full))
			pt.mock.ExpectRollback()
			req := funcapi.RawMethodRequest{}
			if !tc.auto {
				req.Args = []string{"statement:" + statementOptionID(id)}
			}

			resp := pt.handle(req)
			require.Equal(t, 200, resp.Status, resp.Message)
			var counters []string
			for _, opt := range selectorOptions(t, resp) {
				before, _, found := strings.Cut(opt.Name, " · shop · ")
				require.True(t, found, opt.Name)
				_, counter, found := strings.Cut(before, " · ")
				require.True(t, found, opt.Name)
				counters = append(counters, counter)
			}
			assert.Equal(t, tc.want, counters)
		})
	}
}

func TestFuncQueryPlan_AutomaticSelectionUsesRolePreview(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	statement := shopStatement("[7]", "SELECT 7 AS negative_role_preview")
	statement.database = new("skipme")
	statement.startupName = "skipme"
	statement.roleName = new("other")
	statement.roleDecision = "denied"
	statement.roleOID = new(12)
	pt.expectStatements(statement, stmtJoin)

	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 200, resp.Status, resp.Message)
	options := selectorOptions(t, resp)
	require.Len(t, options, 2)
	assert.True(t, options[0].Disabled)
	wire := resp.RequiredParams[0].RequiredParam()["options"].([]map[string]any)
	assert.NotContains(t, wire[0], "defaultSelected")
	assert.Equal(t, true, wire[1]["defaultSelected"])
	assert.Equal(t, []string{"shop"}, pt.databases)
	assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " +
		strings.TrimSuffix(*stmtJoin.text, ";")})
}

func TestFuncQueryPlan_AutomaticSelectionRoundTrips(t *testing.T) {
	const latency = 25 * time.Millisecond
	pt := newPlanTest(t, Config{Timeout: 2 * time.Second})
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgssSource, pgssColumns111)

	var columns []string
	for i := 1; i <= 350; i++ {
		columns = append(columns, fmt.Sprintf("customer_property_%03d", i))
	}
	projection := "SELECT " + strings.Join(columns, ", ")
	var ranked []providerStatement
	for i := range 105 {
		id := fmt.Sprintf("[16384, 10, %d, true]", i+1)
		text := projection + fmt.Sprintf(" FROM customer_archive_%03d FOR SHARE", i)
		ranked = append(ranked, shopStatement(id, text))
	}
	require.Len(t, *ranked[0].text, 8091)
	winner := shopStatement("[106]", "SELECT id FROM orders")
	ranked = append(ranked, winner)
	pt.expectRankedRead(500).WillDelayFor(latency).WillReturnRows(previewStatementRows(ranked...))
	// Each read after the singleton fits 32 full texts. An unexpected sixth read fails the test.
	var offset int
	for _, count := range []int{1, 32, 32, 32, 8} {
		batch := ranked[offset : offset+count]
		var ids []string
		for _, stmt := range batch {
			ids = append(ids, stmt.rowID)
		}
		pt.expectFullRead(ids...).WillDelayFor(latency).WillReturnRows(statementRows(batch...))
		offset += count
	}
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 200, resp.Status, resp.Message)
	// The candidates that lock rows can never show a plan.
	assert.Equal(t, []funcapi.ParamOption{
		{ID: statementOptionID(winner.rowID), Name: "SELECT id FROM orders · shop · app", Default: true},
	}, selectorOptions(t, resp))
	assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " + *winner.text})
}

func TestFuncQueryPlan_AutomaticSelectionRankOrder(t *testing.T) {
	selectPrefix := "SELECT " + strings.Repeat(" ", maxQueryTextLength)
	ranked := []providerStatement{
		shopStatement("[1]", selectPrefix+"1"),
		shopStatement("[2]", selectPrefix+"2"),
		shopStatement("[3]", "UPDATE orders SET status = 0"),
		shopStatement("[4]", selectPrefix+"4"),
		shopStatement("[5]", selectPrefix+"5"),
		shopStatement("[6]", selectPrefix+"6 FROM orders FOR SHARE"),
		shopStatement("[7]", "SELECT 7"),
		shopStatement("[8]", selectPrefix+"8"),
	}
	for _, firstWins := range []bool{true, false} {
		t.Run(fmt.Sprintf("firstWins=%t", firstWins), func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			pt.expectRankedRead(500).WillReturnRows(previewStatementRows(ranked...))
			winner := ranked[0]
			if firstWins {
				pt.expectFullRead("[1]").WillReturnRows(statementRows(winner))
			} else {
				pt.expectFullRead("[1]").WillReturnRows(emptyStatementRows(true))
				winner = shopStatement("[4]", *ranked[3].text+" /* current representative */")
				// [2] disappeared, [3] was already disabled, and [7] stops speculative reads.
				pt.expectFullRead("[2]", "[4]", "[5]", "[6]").
					WillReturnRows(statementRows(ranked[5], ranked[4], winner))
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " + *winner.text})
			// The data change and the statements found gone or locking rows can never show a plan. A preview
			// shows its text, here only the command.
			var ids, names, defaults []string
			for _, opt := range selectorOptions(t, resp) {
				ids, names = append(ids, opt.ID), append(names, opt.Name)
				if opt.Default {
					defaults = append(defaults, opt.ID)
				}
			}
			wantIDs := []string{"[1]", "[2]", "[4]", "[5]", "[6]", "[7]", "[8]"}
			if !firstWins {
				wantIDs = []string{"[4]", "[5]", "[7]", "[8]"}
			}
			for i, id := range wantIDs {
				wantIDs[i] = statementOptionID(id)
			}
			assert.Equal(t, wantIDs, ids)
			assert.Equal(t, []string{statementOptionID(winner.rowID)}, defaults)
			assert.Equal(t, "SELECT · shop · app", names[len(names)-1])
		})
	}
}

func TestFuncQueryPlan_AutomaticSelectionLargeRow(t *testing.T) {
	long := "SELECT " + strings.Repeat(" ", maxQueryTextLength) + "1"
	ranked := []providerStatement{
		shopStatement("[1]", long),
		shopStatement("[2]", long),
		shopStatement("[3]", long+strings.Repeat(" ", 256<<10)),
		shopStatement("[4]", long),
		shopStatement("[5]", long),
	}
	for _, status := range []int{404, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			pt.expectRankedRead(500).WillReturnRows(previewStatementRows(ranked...))
			for _, id := range []string{"[1]", "[2]", "[3]"} {
				pt.expectFullRead(id).WillReturnRows(emptyStatementRows(true))
			}
			last := pt.expectFullRead("[4]", "[5]")
			if status == 404 {
				last.WillReturnRows(emptyStatementRows(true))
			} else {
				last.WillReturnError(&pgconn.PgError{Code: "22P05", Message: "untranslatable character"})
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, status, resp.Status, resp.Message)
			if status == 503 {
				assert.Contains(t, resp.Message, "22P05")
				assert.Contains(t, resp.Message, `"extensions"."pg_stat_statements"`)
			}
			assert.Empty(t, pt.databases)
		})
	}
}

type planConnectionAttempts struct {
	testDeps
	listing, target int
}

func (d *planConnectionAttempts) Conn(context.Context) (*sql.Conn, bool, error) {
	d.listing++
	return nil, false, ErrNotReady
}

func (d *planConnectionAttempts) ConnectDatabase(context.Context, string) (PlanConn, error) {
	d.target++
	return nil, ErrNotReady
}

func TestFuncQueryPlan_InaccessibleDatabase(t *testing.T) {
	blocked := shopStatement(`[42, 10, 123, true]`, "SELECT count(*) FROM inventory")
	blocked.database, blocked.startupName, blocked.databaseOID = new("internal"), "internal", new(42)
	blocked.databaseBlocked = true
	option := statementOptionID(blocked.rowID)
	tests := map[string]struct {
		args   []string
		status int
	}{
		"automatic": {status: 200},
		"generic":   {args: []string{"plan:generic"}, status: 200},
		"explicit":  {args: []string{"statement:" + option}, status: 400},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatements(blocked, stmtJoin)

			resp := pt.handle(funcapi.RawMethodRequest{Args: tc.args})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			if tc.status == 400 {
				assert.Contains(t, resp.Message, "cannot connect")
				assert.Empty(t, pt.databases)
				return
			}
			assert.Equal(t, []string{"shop"}, pt.databases)
			opts := selectorOptions(t, resp)
			require.Len(t, opts, 2)
			assert.True(t, opts[0].Disabled)
			assert.Contains(t, opts[0].Name, "cannot connect")
			assert.True(t, opts[1].Default)
		})
	}
}
