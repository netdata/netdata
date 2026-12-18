// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"bufio"
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.DSN = ""
	require.ErrorContains(t, c.Init(t.Context()), "dsn not set")
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	c.db = db
	require.NoError(t, c.Init(t.Context()))
	mock.ExpectClose()
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Nil(t, c.db)
	_, err = c.handler.MethodParams(t.Context(), "top-queries")
	assert.Error(t, err)
	assert.Nil(t, c.db)
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		versionError bool
		empty        bool
	}{
		"all views available": {},
		"version is optional": {versionError: true},
		"no rows":             {empty: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, mock := mockCollector(t)
			if tc.versionError {
				mock.ExpectQuery(queryVersion).WillReturnError(errors.New("version unavailable"))
			} else {
				expectVersion(t, mock)
			}
			for _, q := range statsQueries {
				var rows []byte
				if !tc.empty {
					rows = fixture(t, q.file)
				}
				mockExpect(t, mock, q.query, rows)
			}
			err := c.Check(t.Context())
			if tc.empty {
				require.ErrorContains(t, err, "no metrics")
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_QueryErrors(t *testing.T) {
	for _, failed := range statsQueries {
		t.Run(failed.file, func(t *testing.T) {
			c, mock := mockCollector(t)
			expectVersion(t, mock)
			failure := errors.New("query failed")
			expectFailure := func() {
				for _, q := range statsQueries {
					if q.query == failed.query {
						mock.ExpectQuery(q.query).WillReturnError(failure)
						return
					}
					mockExpect(t, mock, q.query, fixture(t, q.file))
				}
			}
			expectFailure()
			require.ErrorIs(t, c.Check(t.Context()), failure)
			expectFailure()
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorIs(t, err, failure)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, mock := mockCollector(t)
	expectVersion(t, mock)
	expectStats(t, mock)
	require.NoError(t, c.Check(t.Context()))
	expectStats(t, mock)
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assertDocumentedLabels(t, plan)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	reader := c.MetricStore().Read(metrix.ReadFlatten())
	backend := metrix.Labels{"hostgroup": "10", "host": "back001-db-master", "port": "6001"}
	for name, tc := range map[string]struct {
		labels metrix.Labels
		want   float64
	}{
		"client_connections_connected":                {nil, 3},
		"questions":                                   {nil, 100638067},
		"queries_frontends_bytes_recv":                {nil, 7434816962},
		"jemalloc_resident":                           {nil, 403759104},
		"mysql_user_frontend_connections":             {metrix.Labels{"user": "second_user"}, 3},
		"mysql_user_frontend_connections_utilization": {metrix.Labels{"user": "second_user"}, 20},
		"mysql_command_total_cnt":                     {metrix.Labels{"command": "SELECT", "measure_field": "total_cnt"}, 68490650},
		"mysql_command_total_time_us":                 {metrix.Labels{"command": "SELECT", "measure_field": "total_time_us"}, 4673958076637},
		"mysql_command_cnt_100us":                     {metrix.Labels{"command": "SELECT", "measure_field": "cnt_100us"}, 32185976},
		"mysql_command_cnt_infs":                      {metrix.Labels{"command": "SELECT", "measure_field": "cnt_infs"}, 1870},
		"backend_connections_free":                    {backend, 423},
		"backend_connections_used":                    {backend, 69},
		"backend_connections_ok":                      {backend, 524},
		"backend_connections_err":                     {backend, 0},
		"backend_bytes_sent":                          {backend, 9858463664},
		"backend_bytes_recv":                          {backend, 145193069937},
		"backend_queries":                             {backend, 8970367},
		"backend_latency_us":                          {backend, 17684},
	} {
		v, ok := reader.Value(name, tc.labels)
		assert.True(t, ok, name)
		assert.Equal(t, tc.want, v, name)
	}
	counts := map[string]map[string]float64{}
	reader.ForEachSeries(func(name string, labels metrix.LabelView, n float64) {
		if !strings.HasPrefix(name, "hostgroup_backends_") {
			return
		}
		hg, _ := labels.Get("hostgroup")
		status, _ := labels.Get("measure_field")
		if counts[hg] == nil {
			counts[hg] = map[string]float64{}
		}
		counts[hg][status] = n
	})
	assert.Equal(t, map[string]map[string]float64{
		"10": {"online": 1, "shunned": 0, "offline_soft": 0, "offline_hard": 0},
		"11": {"online": 2, "shunned": 0, "offline_soft": 0, "offline_hard": 0},
		"20": {"online": 1, "shunned": 0, "offline_soft": 0, "offline_hard": 0},
		"21": {"online": 0, "shunned": 0, "offline_soft": 0, "offline_hard": 1},
		"31": {"online": 0, "shunned": 1, "offline_soft": 1, "offline_hard": 0},
	}, counts)
}

func TestCollector_ColumnOrderAndUnknownStatus(t *testing.T) {
	c, mock := mockCollector(t)
	expectVersion(t, mock)
	mockExpect(t, mock, queryStatsMySQLGlobal, nil)
	mockExpect(t, mock, queryStatsMySQLMemoryMetrics, nil)
	mockExpect(t, mock, queryStatsMySQLCommandsCounters, nil)
	mockExpect(t, mock, queryStatsMySQLUsers, []byte(`frontend_max_connections | username | frontend_connections
  0 | unlimited | 2
  3 | app.one | 1
  3 | app_one | 2`))
	mockExpect(t, mock, queryStatsMySQLConnectionPool, []byte(`status | srv_host | srv_port | hg | Queries
  SHUNNED | db | 3306 | 1 | 80
  UNKNOWN | db | 3306 | 2 | 10`))
	mx, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		`mysql_user_frontend_connections{user="unlimited"}`:                                 2,
		`mysql_user_frontend_connections_utilization{user="unlimited"}`:                     0,
		`mysql_user_frontend_connections{user="app.one"}`:                                   1,
		`mysql_user_frontend_connections_utilization{user="app.one"}`:                       33,
		`mysql_user_frontend_connections{user="app_one"}`:                                   2,
		`mysql_user_frontend_connections_utilization{user="app_one"}`:                       66,
		`backend_queries{host="db",hostgroup="1",port="3306"}`:                              80,
		`backend_queries{host="db",hostgroup="2",port="3306"}`:                              10,
		`backend_status{backend_status="online",host="db",hostgroup="1",port="3306"}`:       0,
		`backend_status{backend_status="shunned",host="db",hostgroup="1",port="3306"}`:      1,
		`backend_status{backend_status="offline_soft",host="db",hostgroup="1",port="3306"}`: 0,
		`backend_status{backend_status="offline_hard",host="db",hostgroup="1",port="3306"}`: 0,
		`backend_status{backend_status="online",host="db",hostgroup="2",port="3306"}`:       0,
		`backend_status{backend_status="shunned",host="db",hostgroup="2",port="3306"}`:      0,
		`backend_status{backend_status="offline_soft",host="db",hostgroup="2",port="3306"}`: 0,
		`backend_status{backend_status="offline_hard",host="db",hostgroup="2",port="3306"}`: 0,
		`hostgroup_backends_online{hostgroup="1",measure_field="online"}`:                   0,
		`hostgroup_backends_shunned{hostgroup="1",measure_field="shunned"}`:                 1,
		`hostgroup_backends_offline_soft{hostgroup="1",measure_field="offline_soft"}`:       0,
		`hostgroup_backends_offline_hard{hostgroup="1",measure_field="offline_hard"}`:       0,
		`hostgroup_backends_online{hostgroup="2",measure_field="online"}`:                   0,
		`hostgroup_backends_shunned{hostgroup="2",measure_field="shunned"}`:                 0,
		`hostgroup_backends_offline_soft{hostgroup="2",measure_field="offline_soft"}`:       0,
		`hostgroup_backends_offline_hard{hostgroup="2",measure_field="offline_hard"}`:       0,
	}, mx)
}

func TestCollector_AbortExpiryAndRecovery(t *testing.T) {
	c, mock := mockCollector(t)
	engine := collecttest.NewChartEngine(t, c)
	expectVersion(t, mock)
	expectStats(t, mock)
	first := collecttest.CollectPlan(t, c, engine)
	dynamicIDs := func(plan chartengine.Plan) []string {
		var ids []string
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok && len(a.Labels) > 0 {
				ids = append(ids, a.ChartID)
			}
		}
		return ids
	}
	want := dynamicIDs(first)
	require.NotEmpty(t, want)

	// Late row failure must roll back even the readings already staged from other tables.
	mockExpect(t, mock, queryStatsMySQLGlobal, []byte("Variable_Name | Variable_Value\nQuestions | 99"))
	mockExpect(t, mock, queryStatsMySQLMemoryMetrics, nil)
	mockExpect(t, mock, queryStatsMySQLCommandsCounters, nil)
	mockExpect(t, mock, queryStatsMySQLUsers, nil)
	failure := errors.New("incomplete result")
	rows := sqlmock.NewRows([]string{"hg", "srv_host", "srv_port", "status"}).
		AddRow("1", "db", "3306", "ONLINE").AddRow("1", "db", "3307", "SHUNNED").RowError(1, failure)
	mock.ExpectQuery(queryStatsMySQLConnectionPool).WillReturnRows(rows).RowsWillBeClosed()
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, failure)
	assert.EqualValues(t, 1, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	v, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("questions", nil)
	require.True(t, ok)
	assert.EqualValues(t, 100638067, v)
	expectStats(t, mock)
	recovered := collecttest.CollectPlan(t, c, engine)
	for _, a := range recovered.Actions {
		assert.IsType(t, chartengine.UpdateChartAction{}, a)
	}

	// Stay absent beyond the store retention window. Static charts must survive gaps.
	for i := range 12 {
		mockExpect(t, mock, queryStatsMySQLGlobal, []byte("Variable_Name | Variable_Value\nQuestions | 100"))
		for _, q := range statsQueries[1:] {
			mockExpect(t, mock, q.query, nil)
		}
		var removed []string
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			if a, ok := action.(chartengine.RemoveChartAction); ok {
				removed = append(removed, a.ChartID)
			}
		}
		if i == 0 {
			assert.ElementsMatch(t, want, removed)
		} else {
			assert.Empty(t, removed)
		}
	}
	expectStats(t, mock)
	assert.ElementsMatch(t, want, dynamicIDs(collecttest.CollectPlan(t, c, engine)))
}

func TestCollector_Canceled(t *testing.T) {
	c, _ := mockCollector(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := store.CycleController()
	cc.BeginCycle()
	defer cc.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

var statsQueries = []struct{ query, file string }{
	{queryStatsMySQLGlobal, "stats_mysql_global.txt"},
	{queryStatsMySQLMemoryMetrics, "stats_memory_metrics.txt"},
	{queryStatsMySQLCommandsCounters, "stats_mysql_commands_counters.txt"},
	{queryStatsMySQLUsers, "stats_mysql_users.txt"},
	{queryStatsMySQLConnectionPool, "stats_mysql_connection_pool .txt"},
}

func mockCollector(t *testing.T) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	c := New()
	c.db = db
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() {
		mock.ExpectClose()
		c.Cleanup(context.Background())
		assert.NoError(t, mock.ExpectationsWereMet())
	})
	return c, mock
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	require.NoError(t, err)
	require.NotEmpty(t, b)
	return b
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	return readFile(t, "testdata/v2.0.10/"+name)
}

func expectVersion(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	mockExpect(t, mock, queryVersion, fixture(t, "version.txt"))
}

func expectStats(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	for _, q := range statsQueries {
		mockExpect(t, mock, q.query, fixture(t, q.file))
	}
}

func mustMockRows(t *testing.T, data []byte) *sqlmock.Rows {
	rows, err := prepareMockRows(data)
	require.NoError(t, err)
	return rows
}

func mockExpect(t *testing.T, mock sqlmock.Sqlmock, query string, rows []byte) {
	mock.ExpectQuery(query).WillReturnRows(mustMockRows(t, rows)).RowsWillBeClosed()
}

func prepareMockRows(data []byte) (*sqlmock.Rows, error) {
	if len(data) == 0 {
		return sqlmock.NewRows(nil), nil
	}

	r := bytes.NewReader(data)
	sc := bufio.NewScanner(r)

	var numColumns int
	var rows *sqlmock.Rows

	for sc.Scan() {
		s := strings.TrimSpace(strings.Trim(sc.Text(), "|"))
		switch {
		case s == "",
			strings.HasPrefix(s, "+"),
			strings.HasPrefix(s, "ft_boolean_syntax"):
			continue
		}

		parts := strings.Split(s, "|")
		for i, v := range parts {
			parts[i] = strings.TrimSpace(v)
		}

		if rows == nil {
			numColumns = len(parts)
			rows = sqlmock.NewRows(parts)
			continue
		}

		if len(parts) != numColumns {
			return nil, fmt.Errorf("prepareMockRows(): columns != values (%d/%d)", numColumns, len(parts))
		}

		values := make([]driver.Value, len(parts))
		for i, v := range parts {
			values[i] = v
		}
		rows.AddRow(values...)
	}

	if rows == nil {
		return nil, errors.New("prepareMockRows(): nil rows result")
	}

	return rows, sc.Err()
}
