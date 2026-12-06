// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"errors"
	"strconv"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncQueryPlan_RolePrivilege(t *testing.T) {
	const rowID = `[16384, 12, "-7", true]`
	const subject = "SELECT 12 AS role_check_subject"
	tests := []struct {
		name            string
		widen           bool
		previewDecision string
		previewReason   string
		targetRow       []string
		targetErr       error
		wantStatus      int
	}{
		{
			name: "safe widening stays allowed on target", widen: true,
			previewDecision: "allowed", targetRow: []string{"allowed", "app"}, wantStatus: 200,
		},
		{
			name:            "default permission revoked on target",
			previewDecision: "allowed", targetRow: []string{"denied", "app"}, wantStatus: 400,
		},
		{
			name: "widening allowed on listing and refused on target", widen: true,
			previewDecision: "allowed", targetRow: []string{"unsafe", "app"}, wantStatus: 503,
		},
		{
			name: "negative preview checks target and refuses", previewReason: reasonRoleCannotAssume,
			previewDecision: "denied", targetRow: []string{"denied", "app"}, wantStatus: 400,
		},
		{
			name: "negative preview checks target and can plan", previewReason: reasonRoleCannotAssume,
			previewDecision: "denied", targetRow: []string{"allowed", "renamed"}, wantStatus: 200,
		},
		{
			name: "unsafe preview checks target and can plan", widen: true, previewReason: reasonUnsafeWidening,
			previewDecision: "unsafe", targetRow: []string{"allowed", "app"}, wantStatus: 200,
		},
		{
			name:            "role missing on target",
			previewDecision: "allowed", targetRow: []string{"missing", ""}, wantStatus: 400,
		},
		{
			name:            "unknown decision refuses",
			previewDecision: "allowed", targetRow: []string{"unexpected", "app"}, wantStatus: 503,
		},
		{
			name:            "allowed requires a role name",
			previewDecision: "allowed", targetRow: []string{"allowed", ""}, wantStatus: 503,
		},
		{
			name:            "malformed decision refuses",
			previewDecision: "allowed", targetRow: []string{"allowed"}, wantStatus: 503,
		},
		{
			name:            "role query error refuses",
			previewDecision: "allowed", targetErr: errors.New("role query result is ambiguous"), wantStatus: 503,
		},
	}
	for _, version := range []int{130016, 170002} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			parseKind := "parse"
			roleOption := "SET"
			if version < 160000 {
				parseKind = "query"
				roleOption = "MEMBER"
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					cfg := Config{}
					cfg.Functions.QueryPlan.PlanAllStatements = tc.widen
					row := shopStatement(rowID, subject)
					row.roleDecision = tc.previewDecision
					row.roleOID = new(12)
					setup := func() *planTest {
						pt := newPlanTest(t, cfg)
						pt.expectVersion("170002")
						pt.expectStatements(row)
						return pt
					}

					infoTest := setup()
					info := infoTest.handle(funcapi.RawMethodRequest{Info: true})
					require.Equal(t, 200, info.Status, info.Message)
					options := selectorOptions(t, info)
					require.Len(t, options, 1)
					assert.Equal(t, statementOptionID(rowID), options[0].ID)
					assert.Equal(t, tc.previewReason != "", options[0].Disabled)
					if tc.previewReason != "" {
						assert.Contains(t, options[0].Name, selectorReason(tc.previewReason))
					}
					assert.Empty(t, infoTest.databases)

					pt := setup()
					pt.conn.version = strconv.Itoa(version)
					pt.conn.roleRow, pt.conn.roleErr = tc.targetRow, tc.targetErr
					resp := pt.handle(funcapi.RawMethodRequest{
						Args: []string{"statement:" + statementOptionID(rowID)},
					})
					require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
					assert.Equal(t, []string{"shop"}, pt.databases)
					assert.Equal(t, []int{0}, pt.poolInUse)
					assert.True(t, pt.conn.closed)
					wantSetup := targetRoleCalls(version, tc.widen, "12")
					require.GreaterOrEqual(t, len(pt.conn.calls), len(wantSetup))
					beforeDecision := pt.conn.calls[:len(wantSetup)]
					assert.Equal(t, wantSetup, beforeDecision)
					assert.Contains(t, beforeDecision[len(beforeDecision)-1].sql,
						`pg_catalog.pg_has_role(s."roleOID", m.effective_oid, '`+roleOption+`')`)
					for _, call := range beforeDecision {
						assert.NotEqual(t, "parse", call.kind)
						assert.NotContains(t, call.sql, "role_check_subject")
						for _, arg := range call.args {
							assert.NotContains(t, arg, "role_check_subject")
						}
					}
					if tc.wantStatus == 200 {
						assert.Contains(t, pt.conn.calls[len(wantSetup):],
							planCall{kind: parseKind, sql: "PREPARE netdata_query_plan AS " + subject})
						assert.Contains(t, resp.Help, `search_path: "`+tc.targetRow[1]+`", public.`)
						assert.Equal(t, []funcapi.ParamOption{{
							ID:      statementOptionID(rowID),
							Name:    "shop · " + tc.targetRow[1] + " · " + subject,
							Default: true,
						}}, selectorOptions(t, resp))
					} else {
						assert.Len(t, pt.conn.calls, len(wantSetup), "no operations follow a target role refusal")
						assert.Empty(t, resp.Data)
					}
				})
			}
		})
	}
}
