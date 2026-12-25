// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql/driver"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func callRunningQueries(
	ctx context.Context,
	deps Deps,
	cfg RunningQueriesConfig,
	sort string,
) *funcapi.FunctionResponse {
	router := newRouter(deps, logger.New(), FunctionsConfig{
		RunningQueries: cfg,
	})
	params, err := router.MethodParams(ctx, runningQueriesMethodID)
	if err != nil {
		return funcapi.UnavailableResponse(err.Error())
	}
	values := make(map[string][]string)
	if sort != "" {
		values[paramSort] = []string{sort}
	}
	return router.Handle(ctx, runningQueriesMethodID, funcapi.ResolveParams(params, values))
}

func TestRunningQueries_Columns(t *testing.T) {
	var visible, hidden []string
	for _, col := range runningQueriesColumns {
		if col.Visible {
			visible = append(visible, col.Name)
		} else {
			hidden = append(hidden, col.Name)
		}
	}
	assert.NotEmpty(t, visible)
	assert.NotEmpty(t, hidden)
	for _, col := range runningQueriesColumns[:len(visible)] {
		assert.True(t, col.Visible, "%s must come after the visible columns", col.Name)
	}
	response := runningQueriesResponse(nil, runningQueriesSortColumn(""))
	assert.Len(t, response.Columns, len(runningQueriesColumns), "a column key is used twice")
	assert.NoError(t, funcapi.ValidateTreeParent(response.Columns))
}

func TestRunningQueries_MetadataDocumentsFunction(t *testing.T) {
	data, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)
	documented := slices.DeleteFunc(module.Functions, func(f collecttest.MetadataFunction) bool {
		return f.ID != runningQueriesMethodID
	})
	config := runningQueriesFunctionConfig()
	columns, err := collecttest.FunctionResponseColumns(runningQueriesResponse(nil, runningQueriesSortColumn("")))
	require.NoError(t, err)
	assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(documented, []collecttest.ImplementedFunction{{
		ID:         config.ID,
		PublicName: funcapi.FunctionName("mssql", config),
		Parameters: config.RequiredParams,
		Columns:    columns,
	}}, true))
}

func TestRunningQueries_Response(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	sessionFixture{
		requests: [][]driver.Value{
			fixtureRequest{
				id:           57,
				status:       "suspended",
				command:      "UPDATE",
				handle:       []byte{2, 1},
				blockedBy:    60,
				waitType:     "LCK_M_X",
				waitMs:       5000,
				resource:     "KEY: 7",
				transactions: 2,
				cpuMs:        15,
				logicalReads: 20,
				writes:       3,
				started:      6 * time.Second,
				isolation:    4,
				queryHash:    "0x0102",
				databaseID:   7,
			}.values(),
			fixtureRequest{
				id:         58,
				status:     "suspended",
				command:    "BACKUP DATABASE",
				blockedBy:  -2,
				databaseID: 8,
			}.values(),
		},
		transactions: [][]driver.Value{
			{57, serverNow.Add(-6 * time.Second), localAgo(time.Hour), 1000 + 57},
			{60, serverNow.Add(-10 * time.Second), localAgo(time.Hour), 1000 + 60},
		},
		sessions: [][]driver.Value{
			fixtureSession(57, true, "shop", 2),
			fixtureSession(58, true, "backup", 0),
			fixtureSession(60, true, "console", 1),
		},
	}.expect(mock)
	mock.ExpectQuery("sys.databases").WillReturnRows(rowsOf(2, [][]driver.Value{{7, "orders"}}))
	mock.ExpectQuery("dm_exec_connections").WillReturnRows(rowsOf(6, [][]driver.Value{
		{57, "192.0.2.1", []byte{9}, localAgo(time.Hour), fixtureLastStart("sleeping"), localAgo(time.Minute)},
		{60, "192.0.2.2", []byte{3, 1}, localAgo(time.Hour), fixtureLastStart("sleeping"), localAgo(time.Minute)},
		{60, "192.0.2.9", []byte{4, 1}, localAgo(time.Hour), fixtureLastStart("sleeping"), localAgo(time.Minute)},
	}))
	mock.ExpectQuery("dm_exec_sql_text").WillReturnRows(rowsOf(3, [][]driver.Value{
		{0, false, "SELECT 1"},
		{1, false, "UPDATE t SET v = 1"},
	}))

	response := callRunningQueries(t.Context(), &testDeps{
		db: db,
	}, RunningQueriesConfig{}, "")
	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, runningColBlockedSessions, response.DefaultSortColumn)

	ago := func(d time.Duration) int64 { return serverNow.Add(-d).UnixMilli() }
	var got []map[string]any
	for _, values := range response.Data.([][]any) {
		row := make(map[string]any)
		for i, col := range runningQueriesColumns {
			row[col.Name] = values[i]
		}
		got = append(got, row)
	}
	want := []map[string]any{
		{
			"Session": 60, "Blocked Sessions": 1, "Blocked By": nil, "Duration": int64(60000), "Wait Type": nil,
			"Wait Time": nil, "Wait Resource": nil, "Query": "SELECT 1", "Database": "orders", "Application": "console",
			"Host": "host of console", "Login": "login of console", "Status": "sleeping", "Open Transactions": 1,
			"Row ID": "60", "Parent": nil, "Wait Category": nil, "CPU Time": nil, "Logical Reads": nil, "Writes": nil,
			"Command": nil, "Isolation Level": "Read Committed", "Transaction Start": ago(10 * time.Second),
			"Request Start": nil, "Login Time": ago(time.Hour), "Client Address": "192.0.2.2", "Query Hash": nil,
		},
		{
			"Session": 57, "Blocked Sessions": 0, "Blocked By": "60", "Duration": int64(6000), "Wait Type": "LCK_M_X",
			"Wait Time": int64(5000), "Wait Resource": "KEY: 7", "Query": "UPDATE t SET v = 1", "Database": "orders",
			"Application": "shop", "Host": "host of shop", "Login": "login of shop", "Status": "suspended",
			"Open Transactions": 2, "Row ID": "57:0", "Parent": "60", "Wait Category": "Lock", "CPU Time": int64(15),
			"Logical Reads": int64(20), "Writes": int64(3), "Command": "UPDATE", "Isolation Level": "Serializable",
			"Transaction Start": ago(
				6 * time.Second,
			), "Request Start": ago(6 * time.Second), "Login Time": ago(time.Hour),
			"Client Address": "192.0.2.1", "Query Hash": "0x0102",
		},
		{
			"Session": 58, "Blocked Sessions": 0, "Blocked By": "orphaned distributed transaction (-2)",
			"Duration": int64(0), "Wait Type": nil, "Wait Time": nil, "Wait Resource": nil, "Query": "BACKUP DATABASE",
			"Database": nil, "Application": "backup", "Host": "host of backup", "Login": "login of backup",
			"Status": "suspended", "Open Transactions": 0, "Row ID": "58:0", "Parent": nil, "Wait Category": nil,
			"CPU Time": int64(0), "Logical Reads": int64(0), "Writes": int64(0), "Command": "BACKUP DATABASE",
			"Isolation Level": nil, "Transaction Start": nil, "Request Start": ago(0), "Login Time": ago(time.Hour),
			"Client Address": nil, "Query Hash": nil,
		},
	}
	assert.Equal(t, want, got)
}

func TestRunningQueries_Sort(t *testing.T) {
	request := func(id, blockedSessions int, duration, wait, cpu time.Duration, reads int64) *sessionRow {
		row := &sessionRow{
			sessionID:       id,
			session:         &sessionInfo{},
			duration:        duration,
			hasDuration:     true,
			cpuTime:         cpu,
			logicalReads:    reads,
			blockedSessions: blockedSessions,
		}
		if wait > 0 {
			row.wait = sessionWait{
				waitType: "LCK_M_X",
				time:     wait,
			}
		}
		return row
	}
	tests := map[string]struct {
		column string
		tree   bool
		want   string
	}{
		"":                {"Blocked Sessions", true, "4 3 2:0 1:0"},
		"blockedSessions": {"Blocked Sessions", true, "4 3 2:0 1:0"},
		"duration":        {"Duration", false, "3 2:0 1:0 4"},
		"waitTime":        {"Wait Time", false, "2:0 1:0 3 4"},
		"cpuTime":         {"CPU Time", false, "1:0 2:0 3 4"},
		"logicalReads":    {"Logical Reads", false, "2:0 1:0 3 4"},
		"unknown":         {"Blocked Sessions", true, "4 3 2:0 1:0"},
	}

	for sort, test := range tests {
		t.Run(sort, func(t *testing.T) {
			neverRan := idleRow(4)
			neverRan.blockedSessions = 5
			longIdle := idleRow(3)
			longIdle.duration, longIdle.hasDuration = time.Hour, true
			rows := []*sessionRow{
				request(1, 0, time.Second, time.Second, 2*time.Second, 10),
				request(2, 0, time.Minute, 2*time.Second, time.Second, 20),
				longIdle,
				neverRan,
			}
			col := runningQueriesSortColumn(sort)
			sortRunningQueries(rows, col)
			assert.Equal(t, test.want, rowIDs(rows))

			response := runningQueriesResponse(rows, col)
			assert.Equal(t, test.column, response.DefaultSortColumn)
			assert.Contains(t, response.Columns, test.column)
			_, tree := response.Columns[runningColSession].(map[string]any)["tree_parent"]
			assert.Equal(t, test.tree, tree)
		})
	}
}

func TestRunningQueries_RowLimit(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	const (
		requests = runningQueriesLimit + 100
		firstID  = 100
		blocker  = 50
	)
	sessions := [][]driver.Value{fixtureSession(blocker, true, "blocker", 0)}
	var requestRows [][]driver.Value
	for i := range requests {
		request := fixtureRequest{
			id:      firstID + i,
			status:  "running",
			started: time.Duration(requests-i) * time.Hour,
		}
		if i == 0 {
			request.blockedBy = blocker
		}
		requestRows = append(requestRows, request.values())
		sessions = append(sessions, fixtureSession(firstID+i, true, "app", 0))
	}
	mock.ExpectQuery("dm_os_waiting_tasks").WillReturnRows(rowsOf(10, nil))
	mock.ExpectQuery("dm_exec_requests").WillReturnRows(rowsOf(25, requestRows))
	mock.ExpectQuery("dm_tran_session_transactions").WillReturnRows(rowsOf(3, nil))
	for batch := range slices.Chunk(sessions, sessionIDBatch) {
		mock.ExpectQuery("dm_exec_sessions").WillReturnRows(rowsOf(15, batch))
	}
	mock.ExpectQuery("sys.databases").WillReturnRows(rowsOf(2, nil))
	for range runningQueriesLimit / sessionIDBatch {
		mock.ExpectQuery("dm_exec_connections").WillReturnRows(rowsOf(6, nil))
	}

	response := callRunningQueries(t.Context(), &testDeps{
		db: db,
	}, RunningQueriesConfig{}, "duration")
	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, mock.ExpectationsWereMet())

	index := response.Columns["Session"].(map[string]any)["index"].(int)
	var got []any
	for _, row := range response.Data.([][]any) {
		got = append(got, row[index])
	}
	require.Len(t, got, runningQueriesLimit)
	assert.Equal(t, firstID, got[0], "the longest request comes first")
	assert.Contains(t, got, blocker, "the blocker of a listed session, which is idle for the shortest time")
}

func TestRunningQueries_NothingRuns(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	// A server is never without system requests.
	sessionFixture{
		requests: [][]driver.Value{fixtureRequest{
			id:      5,
			status:  "background",
			command: "CHECKPOINT",
		}.values()},
		sessions: [][]driver.Value{fixtureSession(5, false, "system", 0)},
	}.expect(mock)

	response := callRunningQueries(t.Context(), &testDeps{
		db: db,
	}, RunningQueriesConfig{}, "")
	assert.Equal(t, 200, response.Status, response.Message)
	assert.Equal(t, [][]any{}, response.Data, "a missing list is an error to the dashboard")
	assert.Len(t, response.Columns, len(runningQueriesColumns))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRunningQueries_Errors(t *testing.T) {
	denied := mssqlDriver.Error{
		Number:  300,
		Message: "VIEW SERVER STATE permission was denied on object 'server', database 'master'.",
	}
	tests := map[string]struct {
		cfg     RunningQueriesConfig
		info    ServerInfo
		noPool  bool
		prepare func(sqlmock.Sqlmock)
		status  int
		message string
	}{
		"disabled": {
			cfg: RunningQueriesConfig{
				Disabled: true,
			},
			status:  503,
			message: "running-queries function disabled in configuration",
		},
		"before the collector is ready": {
			noPool:  true,
			status:  503,
			message: "collector is still initializing, please retry in a few seconds",
		},
		"no permission": {
			info: ServerInfo{
				MajorVersion: 15,
			},
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("dm_os_waiting_tasks").WillReturnError(denied)
				m.ExpectQuery("ORIGINAL_LOGIN").WithArgs("VIEW SERVER STATE").
					WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", 0))
			},
			status:  403,
			message: missingServerPermission("monitoring", "VIEW SERVER STATE"),
		},
		"no permission on SQL Server 2022": {
			info: ServerInfo{
				MajorVersion: 16,
			},
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("dm_os_waiting_tasks").WillReturnError(denied)
				m.ExpectQuery("ORIGINAL_LOGIN").WithArgs("VIEW SERVER PERFORMANCE STATE").
					WillReturnRows(sqlmock.NewRows([]string{"login", "granted"}).AddRow("monitoring", 0))
			},
			status:  403,
			message: missingServerPermission("monitoring", "VIEW SERVER PERFORMANCE STATE"),
		},
		"timeout": {
			cfg: RunningQueriesConfig{
				Timeout: confopt.Duration(10 * time.Millisecond),
			},
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("dm_os_waiting_tasks").WillDelayFor(5 * time.Second).WillReturnRows(rowsOf(10, nil))
			},
			status:  504,
			message: "running_queries query timed out: the Function timeout is 10ms (functions.running_queries.timeout)",
		},
		"other error": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("dm_os_waiting_tasks").WillReturnRows(rowsOf(10, nil))
				m.ExpectQuery("dm_exec_requests").WillReturnError(errors.New("connection reset"))
			},
			status:  500,
			message: "running queries query failed: reading requests: connection reset",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			deps := &testDeps{
				info: test.info,
			}
			if !test.noPool {
				deps.db = db
			}
			if test.prepare != nil {
				test.prepare(mock)
			}
			response := callRunningQueries(t.Context(), deps, test.cfg, "")
			assert.Equal(t, test.status, response.Status)
			assert.Equal(t, test.message, response.Message)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("disabled after its parameters were read", func(t *testing.T) {
		response := newRouter(&testDeps{}, logger.New(), FunctionsConfig{
			RunningQueries: RunningQueriesConfig{
				Disabled: true,
			},
		}).Handle(t.Context(), runningQueriesMethodID, nil)
		assert.Equal(t, 503, response.Status)
		assert.Equal(t, "running-queries function has been disabled in configuration", response.Message)
	})
}

// A waiter can finish between DMV reads and its session can immediately submit another request 0.
func TestRunningQueries_StaleWait(t *testing.T) {
	const age = 10 * time.Millisecond
	tests := map[string]struct {
		started          time.Duration
		request          int
		connection, task byte
	}{
		"earlier request":                              {9 * time.Second, 0, 1, 2},
		"different request on the same connection":     {age, 1, 1, 2},
		"connection changed in the same datetime tick": {age, 0, 3, 2},
		"task changed in the same datetime tick":       {age, 0, 1, 3},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			req := fixtureRequest{
				id: 57, status: "running", command: "SELECT", started: age,
				connection: []byte{1}, task: []byte{2},
			}
			sessionFixture{
				waits: [][]driver.Value{{
					57, test.request, 60, "LCK_M_X", 8000, "lock", localAgo(test.started),
					[]byte{test.connection}, []byte{test.task}, localAgo(time.Hour),
				}},
				requests: [][]driver.Value{req.values()},
				sessions: [][]driver.Value{
					fixtureSessionStatus(57, true, "running", "worker", 0),
					fixtureSession(60, true, "previous holder", 0),
				},
			}.expect(mock)
			mock.ExpectQuery("sys.databases").WillReturnRows(rowsOf(2, nil))
			mock.ExpectQuery("dm_exec_connections").WillReturnRows(rowsOf(6, nil))

			response := callRunningQueries(t.Context(), &testDeps{db: db}, RunningQueriesConfig{}, "")
			require.Equal(t, 200, response.Status, response.Message)
			require.NoError(t, mock.ExpectationsWereMet())
			data := response.Data.([][]any)
			require.Len(t, data, 1)
			for _, name := range []string{"Blocked By", "Wait Type", "Wait Time", "Parent"} {
				assert.Nil(t, data[0][response.Columns[name].(map[string]any)["index"].(int)], name)
			}
		})
	}
}

func TestRunningQueries_ReassignedSession(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	replacement := fixtureSession(57, true, "replacement", 0)
	replacement[6] = localAgo(-5 * time.Millisecond)
	replacement[12] = serverNow.Add(10 * time.Millisecond)
	sessionFixture{
		requests: [][]driver.Value{fixtureRequest{id: 57, status: "running", command: "SELECT", started: 8 * time.Second}.values()},
		sessions: [][]driver.Value{replacement},
	}.expect(mock)
	response := callRunningQueries(t.Context(), &testDeps{db: db}, RunningQueriesConfig{}, "")
	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Empty(t, response.Data)
}

func TestRunningQueries_BlockerResumed(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	blocker := fixtureSessionStatus(63, true, "running", "holder", 1)
	blocker[7] = localAgo(-5 * time.Millisecond)
	blocker[12] = serverNow.Add(10 * time.Millisecond)
	blocker[14] = serverNow.Add(5 * time.Millisecond)
	sessionFixture{
		requests: [][]driver.Value{
			fixtureRequest{
				id: 57, status: "suspended", command: "UPDATE", started: time.Second,
				waitType: "LCK_M_X", waitMs: 950, blockedBy: 63,
			}.values(),
		},
		transactions: [][]driver.Value{{63, serverNow.Add(-time.Minute), localAgo(time.Hour), 1000 + 63}},
		sessions:     [][]driver.Value{fixtureSessionStatus(57, true, "running", "worker", 0), blocker},
	}.expect(mock)
	mock.ExpectQuery("sys.databases").WillReturnRows(rowsOf(2, nil))
	mock.ExpectQuery("dm_exec_connections").WillReturnRows(rowsOf(6, [][]driver.Value{
		{63, "192.0.2.1", []byte{2, 1}, localAgo(time.Hour), blocker[7], blocker[8]},
	}))
	response := callRunningQueries(t.Context(), &testDeps{db: db}, RunningQueriesConfig{}, "")
	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, mock.ExpectationsWereMet())
	data := response.Data.([][]any)
	require.Len(t, data, 2)
	cell := func(name string) any { return data[0][response.Columns[name].(map[string]any)["index"].(int)] }
	assert.Equal(t, 63, cell("Session"))
	assert.Equal(t, "running", cell("Status"))
	assert.Nil(t, cell("Query"))
	assert.Equal(t, int64(5), cell("Duration"))
	assert.Equal(t, serverNow.Add(5*time.Millisecond).UnixMilli(), cell("Request Start"))
	assert.Nil(t, cell("CPU Time"))
}
