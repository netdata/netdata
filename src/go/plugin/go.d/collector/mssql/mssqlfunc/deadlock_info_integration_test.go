// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// Exercises repeated deadlocks and truncated statements across SQL Server sources. Leaves a small event file in
// the log folder of the server. Run with MSSQL_DSN of a sysadmin login and
// go test -tags=integration -run TestIntegration_DeadlockInfo.
func TestIntegration_DeadlockInfo(t *testing.T) {
	lab := newSessionLab(t)
	login := lab.newLogin(t)
	permission := lab.info.serverStatePermission()
	lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]", permission, login.name))

	eventSession := lab.newEventSession(t, `ADD EVENT sqlserver.xml_deadlock_report
ADD TARGET package0.event_file (SET filename = N'%[1]s', max_file_size = (10), max_rollover_files = (20))
WITH (MAX_DISPATCH_LATENCY = 5 SECONDS, STARTUP_STATE = ON)`)
	lab.exec(t, fmt.Sprintf("USE master; ALTER EVENT SESSION [%s] ON SERVER STATE = START", eventSession))

	call := func(t *testing.T, cfg DeadlockInfoConfig, args ...string) *funcapi.FunctionResponse {
		t.Helper()
		response := newRouter(&testDeps{
			db:   login.db,
			info: lab.info,
		}, logger.New(), FunctionsConfig{
			DeadlockInfo: cfg,
		}).HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method: deadlockInfoMethodID,
			Args:   args,
		})
		require.Equal(t, 200, response.Status, response.Message)
		return response
	}

	// The API accepts whole seconds. Start in the first full second
	// covered by the new session, before triggering the deadlock.
	start := lab.now(t).Truncate(time.Second).Add(time.Second)
	lab.run(t, "CREATE TABLE dbo.first (id int CONSTRAINT pk_first PRIMARY KEY, v int); INSERT dbo.first VALUES (1, 0)")
	lab.run(t, "CREATE TABLE dbo.second (id int CONSTRAINT pk_second PRIMARY KEY, v int); INSERT dbo.second VALUES (1, 0)")
	lab.run(t, "CREATE PROCEDURE dbo.change_first @id int AS UPDATE dbo.first SET v = v + 1 WHERE id = @id")
	survivor, victim := lab.open(t, "survivor"), lab.open(t, "victim")
	survivor.exec("BEGIN TRAN; UPDATE dbo.first SET v = 1 WHERE id = 1")
	victim.exec("SET DEADLOCK_PRIORITY LOW; BEGIN TRAN; UPDATE dbo.second SET v = 1 WHERE id = 1")
	require.Eventually(t, func() bool { return !lab.now(t).Before(start) }, 5*time.Second, 50*time.Millisecond)
	survivor.start("SET NOCOUNT ON\r\n-- clients on Windows\r\nUPDATE dbo.second SET v = 2 WHERE id = 1\r\nSELECT 1; ROLLBACK")
	lab.waitBlocked(t, survivor)
	_, err := victim.conn.ExecContext(victim.ctx, "EXEC dbo.change_first @id = 1")
	require.ErrorContains(t, err, "deadlock")

	object := func(table string) string { return lab.database + ".dbo." + table }
	want := [][]any{
		{
			"2 sessions, 1 victim", nil, nil, nil, nil, nil, nil, nil,
		},
		{
			fmt.Sprintf("Session %d", victim.id),
			"Victim",
			"victim",
			lab.database,
			object("change_first") + ", line 1",
			fmt.Sprintf("X key lock on %s (pk_second)", object("second")),
			fmt.Sprintf("X key lock on %s (pk_first)", object("first")),
			fmt.Sprint(survivor.id),
		},
		{
			fmt.Sprintf("Session %d", survivor.id),
			"Survivor",
			"survivor",
			lab.database,
			nil,
			fmt.Sprintf("X key lock on %s (pk_first)", object("first")),
			fmt.Sprintf("X key lock on %s (pk_second)", object("second")),
			fmt.Sprint(victim.id),
		},
	}
	// Other tests and the start of the server can add deadlocks and notices.
	deadlocks := func(t *testing.T, response *funcapi.FunctionResponse) [][]any {
		t.Helper()
		rows := tableRows(
			t, response,
			"Deadlock", "Role", "Application", "Database", "Procedure", "Held", "Waited For", "Blocked By",
		)
		var found [][]any
		for i, row := range rows {
			if row[1] == "Victim" && row[3] == lab.database {
				found = append(found, rows[i-1:i+2]...)
			}
		}
		return found
	}
	after := fmt.Sprintf("after:%d", start.Unix())

	// SQL Server keeps events in memory for up to two minutes. The first read must find the deadlock.
	t.Run("the files of system_health", func(t *testing.T) {
		assert.Equal(t, want, deadlocks(t, call(t, DeadlockInfoConfig{SessionName: "none"}, after)))
	})
	t.Run("both event sessions", func(t *testing.T) {
		response := call(t, DeadlockInfoConfig{SessionName: eventSession}, after)
		assert.Equal(t, want, deadlocks(t, response))
		// The event session for deadlocks runs since before the timeframe.
		for _, row := range tableRows(t, response, "Deadlock", "Query") {
			assert.NotContains(t, []any{"Not recorded", "May be incomplete"}, row[0], row[1])
		}
	})
	t.Run("the ring buffer and files", func(t *testing.T) {
		cfg := DeadlockInfoConfig{
			SessionName:   eventSession,
			UseRingBuffer: true,
		}
		assert.Equal(t, want, deadlocks(t, call(t, cfg, after)))
	})
	t.Run("the ring buffer", func(t *testing.T) {
		cfg := DeadlockInfoConfig{
			SessionName:   "none",
			UseRingBuffer: true,
		}
		response := call(t, cfg, after)
		for _, row := range tableRows(t, response, "Query") {
			if text, _ := row[0].(string); strings.Contains(text, "only a part of the ring buffer") {
				t.Skip("the ring buffer of this server is too large to read")
			}
		}
		assert.Equal(t, want, deadlocks(t, response))
	})
	t.Run("statement of the client", func(t *testing.T) {
		var texts []any
		for _, row := range tableRows(t, call(t, DeadlockInfoConfig{}, after), "Application", "Query") {
			if row[0] == "survivor" {
				texts = append(texts, row[1])
			}
		}
		assert.Contains(t, texts, "UPDATE dbo.second SET v = 2 WHERE id = 1")
	})
	t.Run("a timeframe before the deadlock", func(t *testing.T) {
		response := call(
			t,
			DeadlockInfoConfig{SessionName: eventSession},
			fmt.Sprintf("after:%d", start.AddDate(-1, 0, 0).Unix()),
			fmt.Sprintf("before:%d", start.AddDate(-1, 0, 1).Unix()),
		)
		rows := tableRows(t, response, "Deadlock", "Time")
		last := rows[len(rows)-1]
		assert.Equal(t, "Latest report", last[0])
		assert.GreaterOrEqual(t, last[1], start.UnixMilli())
	})
	t.Run("repeated deadlocks with different values and victims", func(t *testing.T) {
		// Reverse the priorities and change the value in the ad hoc statement.
		first, second := lab.open(t, "survivor"), lab.open(t, "victim")
		first.exec("SET DEADLOCK_PRIORITY LOW; BEGIN TRAN; UPDATE dbo.first SET v = 1 WHERE id = 1")
		second.exec("BEGIN TRAN; UPDATE dbo.second SET v = 1 WHERE id = 1")
		second.start("EXEC dbo.change_first @id = 1; ROLLBACK")
		lab.waitBlocked(t, second)
		_, err := first.conn.ExecContext(first.ctx, "UPDATE dbo.second SET v = -7 WHERE id = 1")
		require.ErrorContains(t, err, "deadlock")

		response := call(t, DeadlockInfoConfig{SessionName: eventSession}, after, "view:patterns")
		rows := tableRows(t, response, "Objects", "Deadlocks", "Victims", "Victim Applications")
		assert.Contains(t, rows, []any{object("first") + ", " + object("second"), 2, 2, "survivor, victim"})
	})
	t.Run("a session waits behind another one that waits", func(t *testing.T) {
		holder, reader, writer := lab.open(t, "queue-holder"), lab.open(t, "queue-reader"), lab.open(t, "queue-writer")
		holder.exec("SET DEADLOCK_PRIORITY LOW; BEGIN TRAN; UPDATE dbo.first SET v = 1 WHERE id = 1")
		writer.exec("BEGIN TRAN; UPDATE dbo.second SET v = 1 WHERE id = 1")
		reader.start("SELECT v FROM dbo.first WHERE id = 1")
		lab.waitBlocked(t, reader)
		writer.start("UPDATE dbo.first SET v = 2 WHERE id = 1; ROLLBACK")
		lab.waitBlocked(t, writer)
		_, err := holder.conn.ExecContext(holder.ctx, "UPDATE dbo.second SET v = 2 WHERE id = 1")
		require.ErrorContains(t, err, "deadlock")

		got := make(map[any][]any)
		for _, row := range tableRows(t, call(t, DeadlockInfoConfig{}, after), "Application", "Held", "Blocked By") {
			got[row[0]] = row[1:]
		}
		assert.Equal(t, []any{fmt.Sprintf("X key lock on %s (pk_first)", object("first")), writer.spid()}, got["queue-holder"])
		assert.Equal(t, []any{nil, holder.spid()}, got["queue-reader"])
		assert.Equal(t, []any{
			fmt.Sprintf("X key lock on %s (pk_second)", object("second")),
			reader.spid() + " (ahead in queue)",
		}, got["queue-writer"])
	})
	t.Run("an earlier batch prefix is not the waiting statement", func(t *testing.T) {
		long := lab.open(t, "long-batch")
		other := lab.open(t, "other")
		long.exec("BEGIN TRAN; UPDATE dbo.t SET v=1 WHERE id=1")
		other.exec("SET DEADLOCK_PRIORITY LOW; BEGIN TRAN; UPDATE dbo.t SET v=2 WHERE id=2")
		long.start("SELECT 101; /*" + strings.Repeat("x", 1600) + "*/ UPDATE dbo.t SET v=3 WHERE id=2; SELECT 5")
		lab.waitBlocked(t, long)
		_, err := other.conn.ExecContext(other.ctx, "UPDATE dbo.t SET v=4 WHERE id=1")
		require.ErrorContains(t, err, "deadlock")
		resp := call(t, DeadlockInfoConfig{SessionName: eventSession}, after)
		for _, row := range tableRows(t, resp, "Database", "Application", "Query", "Batch", "Same Pattern", "Pattern") {
			if row[0] == lab.database && row[1] == "long-batch" {
				require.Contains(t, row[3], "SELECT 101")
				assert.NotContains(t, row[3], "UPDATE")
				if row[2] != nil {
					// Some versions provide the waiting statement in the execution stack.
					assert.Contains(t, row[2], "UPDATE dbo.t")
				} else {
					assert.Nil(t, row[4])
					assert.Nil(t, row[5])
					summary := call(t, DeadlockInfoConfig{SessionName: eventSession}, after, "view:patterns")
					rows := tableRows(t, summary, "Queries", "Applications")
					var noticed bool
					for _, pattern := range rows {
						noticed = noticed || strings.Contains(pattern[0].(string), "Unidentified statements")
						assert.NotContains(t, fmt.Sprint(pattern[1]), "long-batch")
					}
					assert.True(t, noticed, "missing notice for an unidentified waiting statement")
				}
				return
			}
		}
		t.Fatal("deadlock missing for the long batch")
	})
}

// Exercise the production projection with copies whose timestamps straddle a
// whole second. Use a graph larger than the old HASHBYTES limit and differing
// event envelopes. No SQL objects are created.
func TestIntegration_DeadlockInfoWindow(t *testing.T) {
	lab := newServerLab(t)
	db := lab.admin
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if !lab.info.supportsLargeHashInputs() {
		t.Skip("older servers compare full graphs in Go")
	}
	const cut = "2026-01-01T00:00:01.000Z"
	const before = "2026-01-01T00:00:00.999Z"
	query := strings.Replace(queryDeadlockEvents, "sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL)",
		"(SELECT N'file' AS file_name, N'xml_deadlock_report' AS object_name, @event AS event_data)", 1)
	graph := "<deadlock><process-list>" + "😀" + strings.Repeat("x", 5000) + "</process-list></deadlock>"
	project := func(at, xml, suffix string) []byte {
		event := "<event timestamp=\"" + at + "\"><value>" + xml + "</value>" + suffix + "</event>"
		var file, ts string
		var data sql.NullString
		var digest []byte
		err := db.QueryRowContext(ctx, query, sql.Named("event", event), sql.Named("from", cut), sql.Named("to", "~"), sql.Named("match", true)).Scan(&file, &ts, &data, &digest)
		require.NoError(t, err)
		assert.Equal(t, at, ts)
		assert.Equal(t, at >= cut, data.Valid)
		require.Len(t, digest, 32)
		return digest
	}
	id := project(before, graph, "")
	local := graphDigest(graph)
	assert.Equal(t, local[:], id)
	assert.Equal(t, id, project(cut, graph, "<action/>"))
	assert.NotEqual(t, id, project(cut, strings.Replace(graph, "x</process-list>", "y</process-list>", 1), ""))
}
