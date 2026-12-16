// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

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
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataVer170Version, _    = os.ReadFile("testdata/v1.7.0/version.txt")
	dataVer1170Version, _   = os.ReadFile("testdata/v1.17.0/version.txt")
	dataVer1170Config, _    = os.ReadFile("testdata/v1.17.0/config.txt")
	dataVer1170Databases, _ = os.ReadFile("testdata/v1.17.0/databases.txt")
	dataVer1170Pools, _     = os.ReadFile("testdata/v1.17.0/pools.txt")
	dataVer1170Stats, _     = os.ReadFile("testdata/v1.17.0/stats.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":       dataConfigJSON,
		"dataConfigYAML":       dataConfigYAML,
		"dataVer170Version":    dataVer170Version,
		"dataVer1170Version":   dataVer1170Version,
		"dataVer1170Config":    dataVer1170Config,
		"dataVer1170Databases": dataVer1170Databases,
		"dataVer1170Pools":     dataVer1170Pools,
		"dataVer1170Stats":     dataVer1170Stats,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		wantFail bool
		config   Config
	}{
		"Success with default": {
			wantFail: false,
			config:   New().Config,
		},
		"Fail when DSN not set": {
			wantFail: true,
			config: Config{
				DSN: "",
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config

			if test.wantFail {
				assert.Error(t, collr.Init(context.Background()))
			} else {
				assert.NoError(t, collr.Init(context.Background()))
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	c, mock := mockCollector(t)
	mockExpect(t, mock, queryShowVersion, dataVer1170Version)
	expectSnapshot(t, mock)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	// The version is checked once, but the client limit is queried on each poll.
	expectSnapshot(t, mock)
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_QueryErrors(t *testing.T) {
	queries := []struct {
		query string
		data  []byte
	}{
		{queryShowVersion, dataVer1170Version},
		{queryShowConfig, dataVer1170Config},
		{queryShowDatabases, dataVer1170Databases},
		{queryShowStats, dataVer1170Stats},
		{queryShowPools, dataVer1170Pools},
	}

	for name, run := range map[string]func(*testing.T, *Collector) error{
		"check":   func(t *testing.T, c *Collector) error { return c.Check(t.Context()) },
		"collect": func(t *testing.T, c *Collector) error { return collectCycle(t, c, t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			for i, step := range queries {
				t.Run(step.query, func(t *testing.T) {
					c, mock := mockCollector(t)
					for _, prev := range queries[:i] {
						mockExpect(t, mock, prev.query, prev.data)
					}
					failure := errors.New("query failed")
					mock.ExpectQuery(step.query).WillReturnError(failure)
					require.ErrorIs(t, run(t, c), failure)
					assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
				})
			}
		})
	}
}

func TestCollector_Version(t *testing.T) {
	tests := map[string]struct {
		version   []byte
		wantError string
	}{
		"minimum":                   {version: []byte("version\nPgBouncer 1.12.0")},
		"just below the minimum":    {version: []byte("version\nPgBouncer 1.11.0"), wantError: "PgBouncer 1.11.0 is not supported"},
		"much older":                {version: dataVer170Version, wantError: "PgBouncer 1.7.0 is not supported"},
		"version sent as a notice":  {version: []byte("version"), wantError: "no version returned"},
		"not PgBouncer":             {version: []byte("version\nPostgreSQL 17.2"), wantError: "not PgBouncer"},
		"response without a number": {version: []byte("version\nPgBouncer"), wantError: "no version number"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, mock := mockCollector(t)

			if test.wantError == "" {
				mockExpect(t, mock, queryShowVersion, test.version)
				expectSnapshot(t, mock)
				require.NoError(t, c.Check(t.Context()))
				return
			}

			// The version is asked again until it is supported.
			for range 2 {
				mockExpect(t, mock, queryShowVersion, test.version)
				require.ErrorContains(t, c.Check(t.Context()), test.wantError)
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, mock := mockCollector(t)
	mockExpect(t, mock, queryShowVersion, dataVer1170Version)
	expectSnapshot(t, mock)
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// Each column is one database in the order of the PgBouncer 1.17 fixture.
	databases := []string{"myprod1", "myprod2", "pgbouncer", "postgres"}
	want := map[string]float64{"client_connections_utilization": 47}
	for metric, values := range map[string][4]float64{
		"cl_active":                      {15, 12, 2, 18},
		"cl_waiting":                     {},
		"cl_cancel_req":                  {},
		"sv_active":                      {15, 11, 0, 18},
		"sv_idle":                        {5, 9, 0, 2},
		"sv_used":                        {},
		"sv_tested":                      {},
		"sv_login":                       {},
		"server_connections_utilization": {},
		"total_wait_time":                {1029555, 993313, 0, 50439622253},
		"maxwait":                        {},
		"total_xact_count":               {12683170, 12538544, 45, 25328823},
		"total_xact_time":                {7223566620, 7144226450, 0, 72471882827},
		"avg_xact_time":                  {575, 581, 0, 2790},
		"total_query_count":              {12683170, 12538544, 45, 25328823},
		"total_query_time":               {7223566620, 7144226450, 0, 72471882827},
		"avg_query_time":                 {575, 581, 0, 2790},
		"total_received":                 {809093651, 799867464, 0, 1615791619},
		"total_sent":                     {1990971542, 1968267687, 0, 3976053858},
	} {
		for i, name := range databases {
			want[fmt.Sprintf(`%s{database=%q,postgres_database=%q}`, metric, name, name)] = values[i]
		}
	}
	assert.Equal(t, want, got)
}

func TestCollector_MultipleUsers(t *testing.T) {
	c, mock := mockCollector(t)
	mockExpect(t, mock, queryShowVersion, dataVer1170Version)
	mockExpect(t, mock, queryShowConfig, []byte("key | value\nmax_client_conn | 30"))
	mockExpect(t, mock, queryShowDatabases, []byte(`name | database | max_connections | current_connections
orders | backend | 12 | 5`))
	mockExpect(t, mock, queryShowStats, []byte(`database | total_xact_count | total_query_count | total_received | total_sent | total_xact_time | total_query_time | total_wait_time | avg_xact_time | avg_query_time
orders | 9 | 12 | 123456789 | 87654321 | 3534 | 4373 | 91 | 51 | 83`))
	mockExpect(t, mock, queryShowPools, []byte(`database | user | cl_active | cl_waiting | cl_cancel_req | sv_active | sv_idle | sv_used | sv_tested | sv_login | maxwait | maxwait_us
orders | a | 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8 | 9 | 10
orders | b | 9 | 8 | 1 | 1 | 3 | 0 | 4 | 4 | 1 | 200`))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := map[string]float64{"client_connections_utilization": 80}
	for key, value := range map[string]float64{
		"cl_active": 10, "cl_waiting": 10, "cl_cancel_req": 4,
		"sv_active": 5, "sv_idle": 8, "sv_used": 6, "sv_tested": 11, "sv_login": 12,
		"server_connections_utilization": 41, "maxwait": 10000210, "total_wait_time": 91,
		"total_xact_count": 9, "total_query_count": 12, "total_received": 123456789, "total_sent": 87654321,
		"total_xact_time": 3534, "total_query_time": 4373, "avg_xact_time": 51, "avg_query_time": 83,
	} {
		want[key+`{database="orders",postgres_database="backend"}`] = value
	}
	assert.Equal(t, want, got)
}

func TestCollector_UnlistedDatabase(t *testing.T) {
	c, mock := mockCollector(t)
	mockExpect(t, mock, queryShowVersion, dataVer1170Version)
	expectDatabases(t, mock, "app | primary", "app | 11")
	require.NoError(t, c.Check(t.Context()))

	// A failed poll does not change the remembered name.
	failure := errors.New("query failed")
	mockExpect(t, mock, queryShowConfig, dataVer1170Config)
	mockExpect(t, mock, queryShowDatabases, []byte("name | database\napp | other"))
	mockExpect(t, mock, queryShowStats, []byte("database | total_query_count\napp | 12"))
	mock.ExpectQuery(queryShowPools).WillReturnError(failure)
	require.ErrorIs(t, c.Check(t.Context()), failure)

	for _, step := range []struct {
		databases, stats string
		wantPostgresName string
	}{
		{databases: "", stats: "app | 13", wantPostgresName: "primary"},
		{databases: "", stats: "app | 14", wantPostgresName: "primary"},
		{databases: "app | replacement", stats: "app | 15", wantPostgresName: "replacement"},
		{databases: "", stats: ""}, // gone, so its name is forgotten
		{databases: "", stats: "app | 16", wantPostgresName: ""},
	} {
		expectDatabases(t, mock, step.databases, step.stats)
		s, err := c.collect(t.Context())
		require.NoError(t, err)
		if step.stats == "" {
			require.Empty(t, s.databases)
			continue
		}
		require.Contains(t, s.databases, "app")
		assert.Equal(t, step.wantPostgresName, s.databases["app"].postgresName)
	}
}

func TestCollector_Canceled(t *testing.T) {
	c, _ := mockCollector(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, collectCycle(t, c, ctx), context.Canceled)
	assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	c.db = db
	mock.ExpectClose()
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.NoError(t, mock.ExpectationsWereMet())
}

func mockCollector(t *testing.T) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	c.db = db
	t.Cleanup(func() {
		mock.ExpectClose()
		c.Cleanup(t.Context())
		assert.NoError(t, mock.ExpectationsWereMet())
	})
	return c, mock
}

func collectCycle(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func expectSnapshot(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	mockExpect(t, mock, queryShowConfig, dataVer1170Config)
	mockExpect(t, mock, queryShowDatabases, dataVer1170Databases)
	mockExpect(t, mock, queryShowStats, dataVer1170Stats)
	mockExpect(t, mock, queryShowPools, dataVer1170Pools)
}

func expectDatabases(t *testing.T, mock sqlmock.Sqlmock, databases, stats string) {
	t.Helper()
	mockExpect(t, mock, queryShowConfig, dataVer1170Config)
	mockExpect(t, mock, queryShowDatabases, []byte("name | database\n"+databases))
	mockExpect(t, mock, queryShowStats, []byte("database | total_query_count\n"+stats))
	mockExpect(t, mock, queryShowPools, []byte("database | user | cl_active"))
}

func mockExpect(t *testing.T, mock sqlmock.Sqlmock, query string, rows []byte) {
	mock.ExpectQuery(query).WillReturnRows(mustMockRows(t, rows)).RowsWillBeClosed()
}

func mustMockRows(t *testing.T, data []byte) *sqlmock.Rows {
	rows, err := prepareMockRows(data)
	require.NoError(t, err)
	return rows
}

func prepareMockRows(data []byte) (*sqlmock.Rows, error) {
	r := bytes.NewReader(data)
	sc := bufio.NewScanner(r)

	var numColumns int
	var rows *sqlmock.Rows

	for sc.Scan() {
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "---") {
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

	return rows, nil
}
