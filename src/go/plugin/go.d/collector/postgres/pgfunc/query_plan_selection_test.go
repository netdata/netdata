// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

type selectionStatement struct {
	id, text string
}

// The fixtures contain ASCII so the source byte count is also the PostgreSQL character count.
func selectionRows(previews bool, stmts ...selectionStatement) *sqlmock.Rows {
	if len(stmts) == 0 {
		return emptyStatementRows(true)
	}
	rows := newStatementRows()
	for _, stmt := range stmts {
		text := stmt.text
		partial := previews && len(text) > maxQueryTextLength
		if partial {
			text = text[:maxQueryTextLength]
		}
		rows.AddRow(stmt.id, text, "shop", "app", len(stmt.text), "allowed", 10, 16384, "shop", true, nil, partial)
	}
	return rows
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
	var ranked []selectionStatement
	for i := range 105 {
		id := fmt.Sprintf("[16384, 10, %d, true]", i+1)
		text := projection + fmt.Sprintf(" FROM customer_archive_%03d FOR SHARE", i)
		ranked = append(ranked, selectionStatement{id, text})
	}
	require.Len(t, ranked[0].text, 8091)
	winner := selectionStatement{"[106]", "SELECT id FROM orders"}
	ranked = append(ranked, winner)
	pt.expectRankedRead(500).WillDelayFor(latency).WillReturnRows(selectionRows(true, ranked...))
	// Each read after the singleton fits 32 full texts. An unexpected sixth read fails the test.
	var offset int
	for _, count := range []int{1, 32, 32, 32, 8} {
		batch := ranked[offset : offset+count]
		var ids []string
		for _, stmt := range batch {
			ids = append(ids, stmt.id)
		}
		pt.expectFullRead(ids...).WillDelayFor(latency).WillReturnRows(selectionRows(false, batch...))
		offset += count
	}
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 200, resp.Status, resp.Message)
	options := selectorOptions(t, resp)
	require.Len(t, options, len(ranked))
	for _, option := range options[:len(ranked)-1] {
		require.True(t, option.Disabled)
	}
	assert.Equal(t, statementOptionID(winner.id), options[len(ranked)-1].ID)
	assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " + winner.text})
}

func TestFuncQueryPlan_AutomaticSelectionRankOrder(t *testing.T) {
	selectPrefix := "SELECT " + strings.Repeat(" ", maxQueryTextLength)
	ranked := []selectionStatement{
		{"[1]", selectPrefix + "1"},
		{"[2]", selectPrefix + "2"},
		{"[3]", "UPDATE orders SET status = 0"},
		{"[4]", selectPrefix + "4"},
		{"[5]", selectPrefix + "5"},
		{"[6]", selectPrefix + "6 FROM orders FOR SHARE"},
		{"[7]", "SELECT 7"},
		{"[8]", selectPrefix + "8"},
	}
	for _, firstWins := range []bool{true, false} {
		t.Run(fmt.Sprintf("firstWins=%t", firstWins), func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			pt.expectRankedRead(500).WillReturnRows(selectionRows(true, ranked...))
			winner := ranked[0]
			if firstWins {
				pt.expectFullRead("[1]").WillReturnRows(selectionRows(false, winner))
			} else {
				pt.expectFullRead("[1]").WillReturnRows(emptyStatementRows(true))
				winner = selectionStatement{"[4]", ranked[3].text + " /* current representative */"}
				// [2] disappeared, [3] was already disabled, and [7] stops speculative reads.
				pt.expectFullRead("[2]", "[4]", "[5]", "[6]").
					WillReturnRows(selectionRows(false, ranked[5], ranked[4], winner))
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " + winner.text})
			options := resp.RequiredParams[0].RequiredParam()["options"].([]map[string]any)
			require.Len(t, options, len(ranked))
			if firstWins {
				assert.Equal(t, true, options[0]["defaultSelected"])
				assert.Contains(t, options[1]["name"], "full text checked on selection")
			} else {
				assert.Contains(t, options[1]["name"], "no longer in the statistics view")
				assert.Equal(t, true, options[3]["defaultSelected"])
				assert.NotContains(t, options[4]["name"], "full text checked on selection")
				assert.Contains(t, options[5]["name"], reasonLocksRows)
				assert.Contains(t, options[7]["name"], "full text checked on selection")
			}
		})
	}
}

func TestFuncQueryPlan_AutomaticSelectionLargeRow(t *testing.T) {
	long := "SELECT " + strings.Repeat(" ", maxQueryTextLength) + "1"
	ranked := []selectionStatement{
		{"[1]", long}, {"[2]", long}, {"[3]", long + strings.Repeat(" ", 256<<10)}, {"[4]", long}, {"[5]", long},
	}
	for _, status := range []int{404, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			pt.expectRankedRead(500).WillReturnRows(selectionRows(true, ranked...))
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
