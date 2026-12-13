// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncQueryPlan_SearchPath(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		startup []string
		setting []string
		role    string
		path    string
		source  string
		refusal string
	}{
		"vertical tab in PostgreSQL 16 identifier": {version: "160000", startup: []string{"$user\v,public", "default", "netdata"}, path: "$user\v,public", source: "server default"},
		"vertical tab after PostgreSQL 17 marker":  {version: "170000", startup: []string{"$user\v,public", "default", "netdata"}, path: "\"app\"\v,public", source: "server default"},
		"shared file":        {startup: []string{"public", "configuration file", "netdata"}, path: "public", source: "server configuration file"},
		"server argument":    {startup: []string{"public", "command line", "netdata"}, path: "public", source: "server command line"},
		"empty default":      {startup: []string{"", "default", "netdata"}, path: "(empty)", source: "server default"},
		"client override":    {startup: []string{"public", "client", "netdata"}, refusal: "Set search_path for the application role or database"},
		"unknown source":     {startup: []string{"public", "unknown", "netdata"}, refusal: "Set search_path for the application role or database"},
		"stale db setting":   {startup: []string{"public", "database", "netdata"}, refusal: "Set search_path for the application role or database"},
		"empty role setting": {startup: []string{"public", "user", "netdata"}, setting: []string{"", "role"}, path: "(empty)", source: "role"},
		"all roles":          {startup: []string{"public", "client", "netdata"}, setting: []string{"sales", "all roles"}, path: "sales", source: "all roles"},
		"role named $user":   {startup: []string{planTestStartupPath, "default", "netdata"}, role: "$user", refusal: "Set an explicit search_path"},
		"own $user role":     {startup: []string{planTestStartupPath, "default", "$user"}, role: "$user", path: planTestStartupPath, source: "server default"},
	} {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.startup, pt.conn.pathRow = tc.startup, tc.setting
			if tc.version != "" {
				pt.conn.version = tc.version
			}
			if tc.role != "" {
				pt.conn.roleRow[1] = tc.role
			}
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			resp := pt.handle(funcapi.RawMethodRequest{})
			if tc.refusal != "" {
				require.Equal(t, 400, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, tc.refusal)
				assert.Empty(t, resp.Data)
				assert.Equal(t, append(targetRoleCalls(170002, false, "10"), planCall{kind: "row", sql: searchPathSQL, args: []string{"10"}}), pt.conn.calls)
			} else {
				require.Equal(t, 200, resp.Status, resp.Message)
				assert.Contains(t, resp.Help, "search_path: "+tc.path+". Source: "+tc.source+".")
			}
		})
	}
}

func TestReplaceUserInSearchPath(t *testing.T) {
	tests := map[string]struct {
		path string
		role string
		want string
	}{
		"default path":            {path: `"$user", public`, role: "app", want: `"app", public`},
		"unquoted user":           {path: `$user,public`, role: "app", want: `"app",public`},
		"unquoted upper user":     {path: `$USER, public`, role: "app", want: `"app", public`},
		"quoted upper is literal": {path: `"$USER", public`, role: "app", want: `"$USER", public`},
		"role needing quote":      {path: `"$user", public`, role: `My "Role"`, want: `"My ""Role""", public`},
		"comma in a schema":       {path: `"a,b", "$user"`, role: "app", want: `"a,b", "app"`},
		"no user element":         {path: `sales, public`, role: "app", want: `sales, public`},
		"quote in unquoted name":  {path: `a"b,$USER`, role: "app", want: `a"b,"app"`},
		"doubled quote and comma": {path: `"a"",b",$user`, role: "app", want: `"a"",b","app"`},
		"unicode identifiers":     {path: "\u00a0$user,$uſer", role: "app", want: "\u00a0$user,$uſer"},
		"empty path":              {path: ``, role: "app", want: ``},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := replaceUserInSearchPath(tc.path, tc.role, "netdata", pgVersion17)
			require.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}
