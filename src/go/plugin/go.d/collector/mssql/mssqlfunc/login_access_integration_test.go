// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	reAdministratorCommand = regexp.MustCompile(`[Rr]un (?:in that database )?as an administrator: ([^;]+;)`)
	reDatabaseCommand      = regexp.MustCompile(`or for a new user in each database: ([^;]+;)`)
)

// The command in the answer is what an administrator copies, so each one has to make the Function work. Creates its own
// databases and logins, and drops them.
func TestIntegration_PermissionCommands(t *testing.T) {
	lab := newPlanLab(t)
	command := func(t *testing.T, re *regexp.Regexp, message string) string {
		t.Helper()
		match := re.FindStringSubmatch(message)
		require.NotNil(t, match, "no command in: %s", message)
		return match[1]
	}
	status := func(t *testing.T, login labLogin, method string) (int, string) {
		t.Helper()
		response := lab.call(t, login.db, FunctionsConfig{}, method, nil)
		return response.Status, response.Message
	}
	serverState := lab.info.serverStatePermission()

	t.Run("no permission on the server", func(t *testing.T) {
		login := lab.newLogin(t)
		lab.run(t, fmt.Sprintf("CREATE USER [%[1]s] FOR LOGIN [%[1]s]", login.name))
		lab.exec(t, fmt.Sprintf("USE master; GRANT CONNECT ANY DATABASE TO [%s]", login.name))
		methods := []string{
			topQueriesMethodID, queryHistoryMethodID, queryPlanMethodID, planHistoryMethodID, runningQueriesMethodID,
			deadlockInfoMethodID, errorInfoMethodID,
		}

		want := missingServerPermission(login.name, serverState)
		for _, method := range methods {
			code, message := status(t, login, method)
			assert.Equal(t, 403, code, method)
			switch method {
			case queryHistoryMethodID, queryPlanMethodID, planHistoryMethodID:
				assert.Contains(t, message, lab.shop, method)
				assert.Contains(t, message, lab.hidden, method)
				assert.Contains(t, message, want, method)
			default:
				assert.Equal(t, want, message, method)
			}
		}
		lab.exec(t, "USE master; "+command(t, reAdministratorCommand, want))
		for _, method := range methods {
			code, message := status(t, login, method)
			assert.Equal(t, 200, code, "%s: %s", method, message)
		}
	})

	t.Run("a missing server grant only affects some databases", func(t *testing.T) {
		login := lab.newLogin(t)
		lab.exec(t, fmt.Sprintf("USE master; GRANT CONNECT ANY DATABASE TO [%s]", login.name))
		lab.run(t, fmt.Sprintf("CREATE USER [%[1]s] FOR LOGIN [%[1]s]; GRANT VIEW DATABASE STATE TO [%[1]s]", login.name))
		for _, row := range planHistoryRows(t, lab.call(t, login.db, FunctionsConfig{}, queryHistoryMethodID, nil)) {
			if text, _ := row["Query"].(string); row["Database"] == nil && strings.Contains(text, "GRANT "+serverState) {
				assert.Contains(t, text, lab.hidden)
				assert.NotContains(t, text, lab.shop)
				return
			}
		}
		t.Fatal("missing server permission notice")
	})

	for name, run := range map[string]func(t *testing.T, message string){
		"no access to the databases, one command for all": func(t *testing.T, message string) {
			lab.exec(t, "USE master; "+command(t, reAdministratorCommand, message))
		},
		"no access to the databases, a user in a database": func(t *testing.T, message string) {
			lab.run(t, command(t, reDatabaseCommand, message))
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, method := range []string{queryHistoryMethodID, queryPlanMethodID, planHistoryMethodID} {
				login := lab.newLogin(t)
				lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]", serverState, login.name))

				code, message := status(t, login, method)
				require.Equal(t, 403, code, method)
				run(t, message)
				code, message = status(t, login, method)
				assert.Equal(t, 200, code, "%s: %s", method, message)
			}
		})
	}

	t.Run("a database denial overrides the server grant", func(t *testing.T) {
		login := lab.newLogin(t)
		lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]; GRANT CONNECT ANY DATABASE TO [%s]", serverState, login.name, login.name))
		lab.run(t, fmt.Sprintf("CREATE USER [%[1]s] FOR LOGIN [%[1]s]; DENY CONNECT TO [%[1]s]", login.name))
		for _, row := range planHistoryRows(t, lab.call(t, login.db, FunctionsConfig{}, queryHistoryMethodID, nil)) {
			if text, _ := row["Query"].(string); row["Database"] == nil && strings.Contains(text, lab.shop) {
				assert.Contains(t, text, "DENY CONNECT")
				assert.NotContains(t, text, "GRANT CONNECT ANY DATABASE")
				assert.NotContains(t, text, "CREATE USER")
				return
			}
		}
		t.Fatal("missing connection denial")
	})

	t.Run("denied in a database", func(t *testing.T) {
		login := lab.newLogin(t)
		lab.exec(t, fmt.Sprintf(
			"USE master; GRANT %[2]s TO [%[1]s]; GRANT CONNECT ANY DATABASE TO [%[1]s]",
			login.name,
			serverState,
		))
		lab.run(t, fmt.Sprintf(
			"CREATE USER [metrics]]reader{names}] FOR LOGIN [%[1]s]; CREATE USER [%[1]s] WITHOUT LOGIN; DENY VIEW DATABASE STATE TO [metrics]]reader{names}]",
			login.name,
		))
		deniedNotice := func() string {
			for _, row := range planHistoryRows(t, lab.call(t, login.db, FunctionsConfig{}, queryHistoryMethodID, nil)) {
				if text, _ := row["Query"].(string); row["Database"] == nil && strings.Contains(text, "is denied") {
					return text
				}
			}
			return ""
		}

		notice := deniedNotice()
		require.Contains(t, notice, lab.shop)
		grant := command(t, reAdministratorCommand, notice)
		require.Contains(t, grant, "TO [metrics]]reader{names}]")
		lab.run(t, grant)
		assert.Empty(t, deniedNotice())
		waitForQueryCapture(t, lab.admin, lab.shop)
		lab.run(t, "SELECT COUNT(*) AS grant_verified FROM dbo.orders")
		assert.Equal(t, lab.shop, lab.find(t, login.db, queryHistoryMethodID, "grant_verified")["Database"])
	})
}
