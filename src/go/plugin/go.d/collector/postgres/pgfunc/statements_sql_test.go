// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildTopQueriesSQL(t *testing.T) {
	tests := map[string]struct {
		src         statsView
		view        map[string]bool
		sort        string
		contains    []string
		notContains []string
	}{
		"pg_stat_statements groups by its key and keeps NOLOGIN roles": {
			src:  pgssSource,
			view: pgssColumns111,
			sort: "calls",
			contains: []string{
				`pg_catalog.json_build_array(q.k_dbid, q.k_userid, q.k_queryid, q.k_toplevel)::pg_catalog.text AS "rowId"`,
				`q.k_queryid::pg_catalog.text AS "queryid"`,
				`q.k_toplevel::pg_catalog.text AS "toplevel"`,
				`FROM "extensions"."pg_stat_statements" s`,
				"GROUP BY s.dbid, s.userid, s.queryid, s.toplevel\n",
				"LEFT JOIN pg_catalog.pg_database d ON d.oid OPERATOR(pg_catalog.=) q.k_dbid",
				"LEFT JOIN pg_catalog.pg_roles r ON r.oid OPERATOR(pg_catalog.=) q.k_userid",
				`pg_catalog.max(s.query) AS "query"`,
				`pg_catalog.sum(s.calls)::pg_catalog.int8 AS "calls"`,
				`pg_catalog.sum(s.total_exec_time)::pg_catalog.float8 AS "totalTime"`,
				`CASE WHEN pg_catalog.sum(s.calls) OPERATOR(pg_catalog.<>) 0 THEN pg_catalog.sum(s.total_exec_time) OPERATOR(pg_catalog./) pg_catalog.sum(s.calls)::pg_catalog.float8 END AS "meanTime"`,
				`pg_catalog.min(s.min_exec_time) FILTER (WHERE s.calls OPERATOR(pg_catalog.>) 0) AS "minTime"`,
				`pg_catalog.sum(s.shared_blk_read_time)::pg_catalog.float8 AS "blkReadTime"`,
				`ORDER BY q."calls" DESC NULLS LAST`,
				"LIMIT 7",
			},
			notContains: []string{"pg_user", "array_agg", "application_name"},
		},
		"pg_stat_monitor totals buckets per statement, application and client": {
			src:  pgsmSource,
			view: pgsmColumns24,
			sort: "totalTime",
			contains: []string{
				"GROUP BY s.dbid, s.userid, s.queryid, s.toplevel, s.application_name, s.client_ip\n",
				`FROM "public"."pg_stat_monitor" s`,
				`(pg_catalog.array_agg(s.query ORDER BY s.bucket_start_time DESC, s.query))[1] AS "query"`,
				`(pg_catalog.array_agg(s.comments ORDER BY s.bucket_start_time DESC) FILTER (WHERE s.comments OPERATOR(pg_catalog.<>) ''))[1] AS "comments"`,
				`(pg_catalog.array_agg(pg_catalog.array_to_string(s.relations, ', ') ORDER BY s.bucket_start_time DESC))[1] AS "relations"`,
				`COALESCE((pg_catalog.array_agg(s.elevel ORDER BY s.bucket_start_time DESC) FILTER (WHERE s.elevel OPERATOR(pg_catalog.>) 0))[1], 0) AS "elevel"`,
				`(pg_catalog.array_agg(s.message ORDER BY s.bucket_start_time DESC) FILTER (WHERE s.elevel OPERATOR(pg_catalog.>) 0))[1] AS "message"`,
				`(pg_catalog.date_part('epoch', pg_catalog.min(s.bucket_start_time)::pg_catalog.timestamptz) OPERATOR(pg_catalog.*) 1000)::pg_catalog.int8 AS "bucketStartTime"`,
				`q.k_client_ip::pg_catalog.text AS "clientIp"`,
				`ORDER BY q."totalTime" DESC NULLS LAST`,
			},
			notContains: []string{"pg_user", "s.planid", "s.bucket,", "s.datname", "WHERE s.cmd_type"},
		},
		"pg_stat_monitor 1.1 identifies the database by name": {
			src:  pgsmSource,
			view: pgsmColumns11,
			sort: "rows",
			contains: []string{
				`pg_catalog.json_build_array(q.k_datname, q.k_userid, q.k_queryid, q.k_toplevel, q.k_application_name, q.k_client_ip)::pg_catalog.text AS "rowId"`,
				"GROUP BY s.datname, s.userid, s.queryid, s.toplevel, s.application_name, s.client_ip\n",
				"LEFT JOIN pg_catalog.pg_database d ON d.datname OPERATOR(pg_catalog.=) q.k_datname",
				"LEFT JOIN pg_catalog.pg_roles r ON r.oid OPERATOR(pg_catalog.=) q.k_userid",
				`pg_catalog.sum(s.rows_retrieved)::pg_catalog.int8 AS "rows"`,
				`CASE WHEN pg_catalog.sum(s.plans_calls) OPERATOR(pg_catalog.<>) 0 THEN pg_catalog.sum(s.total_plan_time) OPERATOR(pg_catalog./) pg_catalog.sum(s.plans_calls)::pg_catalog.float8 END AS "meanPlanTime"`,
				`pg_catalog.min(s.min_plan_time) FILTER (WHERE s.plans_calls OPERATOR(pg_catalog.>) 0) AS "minPlanTime"`,
				`ORDER BY q."rows" DESC NULLS LAST`,
			},
			notContains: []string{"dbid", "s.plans >", "s.rows)"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cols, err := availableColumns(tc.src, tc.view)
			require.NoError(t, err)
			query := rankStatementsSQL(statementsSQL(tc.src, tc.view, cols, identityKeys(tc.view), ""), tc.sort, 7)
			for _, want := range tc.contains {
				assert.Contains(t, query, want)
			}
			for _, unwanted := range tc.notContains {
				assert.NotContains(t, query, unwanted)
			}
		})
	}
}
