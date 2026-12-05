// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestCollector_ActiveSessions(t *testing.T) {
	const header = " datname | wait_event_type | sessions\n---------+-----------------+----------\n"
	const (
		server     = "postgres.active_sessions"
		postgres   = "postgres.db_active_sessions,database=postgres"
		production = "postgres.db_active_sessions,database=production"
	)
	type dimension struct{ chart, name string }
	tests := map[string]struct {
		pgVersion int
		rows      string                // active-session rows below the header
		noQuery   bool                  // the collector neither runs the query nor writes active-session series
		want      map[dimension]float64 // nonzero chart dimensions
	}{
		"each wait event type counts in its class": {
			pgVersion: 140004,
			rows: `
 postgres |                | 10
 postgres | IO             | 9
 postgres | Lock           | 8
 postgres | LWLock         | 7
 postgres | BufferPin      | 6
 postgres | IPC            | 5
 postgres | Client         | 4
 postgres | Timeout        | 3
 postgres | Extension      | 2
 postgres | InjectionPoint | 1
`,
			want: map[dimension]float64{
				{server, "cpu"}:         10,
				{server, "io"}:          9,
				{server, "lock"}:        8,
				{server, "lwlock"}:      7,
				{server, "buffer"}:      6,
				{server, "ipc"}:         5,
				{server, "client"}:      4,
				{server, "timeout"}:     3,
				{server, "extension"}:   2,
				{server, "other"}:       1,
				{postgres, "cpu"}:       10,
				{postgres, "io"}:        9,
				{postgres, "lock"}:      8,
				{postgres, "lwlock"}:    7,
				{postgres, "buffer"}:    6,
				{postgres, "ipc"}:       5,
				{postgres, "client"}:    4,
				{postgres, "timeout"}:   3,
				{postgres, "extension"}: 2,
				{postgres, "other"}:     1,
			},
		},
		"PostgreSQL 19 Buffer waits count as buffer": {
			pgVersion: 190000,
			rows:      " production | Buffer | 2\n",
			want: map[dimension]float64{
				{server, "buffer"}:     2,
				{production, "buffer"}: 2,
			},
		},
		"sessions in a database without database metrics count only for the server": {
			pgVersion: 100000,
			rows:      " postgres | IO | 1\n template1 | IO | 2\n",
			want: map[dimension]float64{
				{server, "io"}:   3,
				{postgres, "io"}: 1,
			},
		},
		"PostgreSQL 9.6 has no backend_type": {
			pgVersion: 90600,
			noQuery:   true,
		},
	}

	classes := []string{"cpu", "io", "lock", "lwlock", "buffer", "ipc", "client", "timeout", "extension", "other"}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			require.NoError(t, c.Init(context.Background()))
			defer c.Cleanup(context.Background())
			db, mock := newRelationsMock(t)
			c.db, c.server.version, c.server.superUser = db, test.pgVersion, new(false)

			renderer := newChartRenderer()
			// Render consecutive samples through the same chart engine.
			cycle := func(rows string) map[dimension]float64 {
				c.resetMetrics()
				mockExpect(t, mock, queryServerCurrentConnectionsUsed(), dataVer140004ServerCurrentConnections)
				mockExpect(t, mock, queryServerConnectionsState(), dataVer140004ServerConnectionsState)
				mockExpect(t, mock, queryCheckpoints(test.pgVersion), dataVer140004Checkpoints)
				mockExpect(t, mock, queryServerUptime(), dataVer140004ServerUptime)
				mockExpect(t, mock, queryTXIDWraparound(), dataVer140004TXIDWraparound)
				mockExpect(t, mock, queryWALWrites(test.pgVersion), dataVer140004WALWrites)
				mockExpect(t, mock, queryCatalogRelations(), dataVer140004CatalogRelations)
				mockExpect(t, mock, queryAutovacuumWorkers(), dataVer140004AutovacuumWorkers)
				if !test.noQuery {
					mockExpect(t, mock, queryXactQueryRunningTime(), dataVer140004XactQueryRunningTime)
					mockExpect(t, mock, queryActiveSessions(), []byte(header+rows))
				}
				require.NoError(t, c.collectServerMetrics())
				mockExpect(t, mock, queryDatabaseStats(), dataVer140004DatabaseStats)
				require.NoError(t, c.collectDatabaseStats())

				publishCycle(t, c)
				got := make(map[dimension]float64)
				for _, chart := range renderer.plan(t, c) {
					if chart.Context != server && chart.Context != "postgres.db_active_sessions" {
						continue
					}
					assert.Equal(t, "stacked", chart.Type, chart.key())
					for _, dim := range chart.Dims {
						require.NotNil(t, dim.Value, "%s/%s", chart.key(), dim.Name)
						got[dimension{chart.key(), dim.Name}] = *dim.Value
					}
				}
				return got
			}

			// Every class is written for the server and for each database with database metrics.
			zeros := make(map[dimension]float64)
			if !test.noQuery {
				for _, chart := range []string{server, postgres, production} {
					for _, class := range classes {
						zeros[dimension{chart, class}] = 0
					}
				}
			}
			want := maps.Clone(zeros)
			maps.Copy(want, test.want)

			assert.Equal(t, want, cycle(test.rows), "cycle with active sessions")
			assert.Equal(t, zeros, cycle(""), "next cycle without active sessions")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestCollector_DurationHeatmaps(t *testing.T) {
	tests := map[string]struct {
		config      string
		xact, query map[string]float64
	}{
		"omitted": {
			config: "{}",
			xact:   map[string]float64{"0.1": 1, "0.5": 1, "1": 0, "2.5": 0, "5": 0, "10": 0, "+Inf": 1},
			query:  map[string]float64{"0.1": 0, "0.5": 1, "1": 0, "2.5": 0, "5": 0, "10": 0, "+Inf": 1},
		},
		"custom transactions, empty queries": {
			config: "transaction_time_histogram: [2, 0.5, 0.5]\nquery_time_histogram: []",
			xact:   map[string]float64{"0.5": 2, "2": 0, "+Inf": 1},
			query:  map[string]float64{"+Inf": 2},
		},
		"empty transactions, custom queries": {
			config: "transaction_time_histogram: []\nquery_time_histogram: [0.25, 4]",
			xact:   map[string]float64{"+Inf": 3},
			query:  map[string]float64{"0.25": 1, "4": 0, "+Inf": 1},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// A userconfig export marshals the supplied settings before the job loads them over its defaults.
			cfg := Config{DSN: "dbname=test"}
			require.NoError(t, yaml.Unmarshal([]byte(tc.config), &cfg))
			data, err := yaml.Marshal(cfg)
			require.NoError(t, err)
			c := New()
			require.NoError(t, yaml.Unmarshal(data, &c.Config))
			require.NoError(t, c.Init(context.Background()))
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			c.db, c.server.version = db, pgVersion10
			t.Cleanup(func() {
				mock.ExpectClose()
				c.Cleanup(context.Background())
				assert.NoError(t, mock.ExpectationsWereMet())
			})
			renderer := newChartRenderer()
			columns := []string{"state", "xact_running_time", "query_running_time"}
			// A failed row scan must not contribute the first row to the next published point.
			interrupted := errors.New("interrupted scan")
			partial := sqlmock.NewRows(columns).AddRow("active", "1", "1").AddRow("active", "2", "2").RowError(1, interrupted)
			mock.ExpectQuery(queryXactQueryRunningTime()).WillReturnRows(partial)
			require.ErrorIs(t, c.collectXactQueryRunningTime(), interrupted)

			for cycle, samples := range []float64{1, 1, 2} {
				rows := sqlmock.NewRows(columns)
				if cycle != 1 {
					rows.AddRow("idle in transaction", "0.1", "3").
						AddRow("active", "0.5", "0.25").
						AddRow("active", "12", "11")
				}
				mock.ExpectQuery(queryXactQueryRunningTime()).WillReturnRows(rows)
				c.resetMetrics()
				require.NoError(t, c.collectXactQueryRunningTime())
				publishCycle(t, c)
				charts := normalizeManifestCycle(renderer.plan(t, c))
				for ctx, want := range map[string]map[string]float64{
					"postgres.transactions_duration": tc.xact,
					"postgres.queries_duration":      tc.query,
				} {
					ch, ok := charts[ctx]
					require.True(t, ok, ctx)
					assert.Equal(t, "heatmap", ch.Type, ctx)
					got := make(map[string]float64)
					for _, dim := range ch.Dims {
						assert.Equal(t, "incremental", dim.Algorithm, ctx)
						got[dim.Name] = *dim.Value
					}
					wantTotal := make(map[string]float64)
					for dim, count := range want {
						wantTotal[dim] = count * samples
					}
					assert.Equal(t, wantTotal, got, "cycle %d, %s", cycle+1, ctx)
				}
			}
		})
	}
}
