// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// The chart manifest records what the collector shows operators per collection cycle, independent of chart and
// dimension IDs: per chart its context, identity and promoted labels, presentation metadata, dimensions with their
// algorithm and value, and chart variables. testdata/v1_chart_manifest.json was rendered from the framework V1
// collector over the scenarios below and is the compatibility oracle for later implementations.
// Regenerate it only from a V1 build: go test -run TestChartManifestV1 -update-v1-manifest.

const v1ManifestPath = "testdata/v1_chart_manifest.json"

type manifestDim struct {
	Name       string   `json:"name"`
	Algorithm  string   `json:"algorithm"`
	Multiplier int      `json:"multiplier"`
	Divisor    int      `json:"divisor"`
	Value      *float64 `json:"value"`
}

type manifestVar struct {
	Name  string   `json:"name"`
	Value *float64 `json:"value"`
}

type manifestChart struct {
	Context  string            `json:"context"`
	Labels   map[string]string `json:"labels"`
	Title    string            `json:"title"`
	Family   string            `json:"family"`
	Units    string            `json:"units"`
	Type     string            `json:"type"`
	Priority int               `json:"priority"`
	Dims     []manifestDim     `json:"dims"`
	Vars     []manifestVar     `json:"vars,omitempty"`
}

func (c manifestChart) key() string {
	keys := slices.Sorted(maps.Keys(c.Labels))
	var sb strings.Builder
	sb.WriteString(c.Context)
	for _, k := range keys {
		fmt.Fprintf(&sb, ",%s=%s", k, c.Labels[k])
	}
	return sb.String()
}

func sortManifestCharts(charts []manifestChart) {
	slices.SortFunc(charts, func(a, b manifestChart) int { return cmp.Compare(a.key(), b.key()) })
}

// manifestScenario drives a collector over sqlmock. Each cycle function registers the queries of that cycle in
// the order the collector issues them.
type manifestScenario struct {
	setup  func(c *Collector)
	cycles []func(t *testing.T, m sqlmock.Sqlmock)
}

var manifestScenarios = map[string]manifestScenario{
	"superuser standby with replication, three cycles": {
		setup: func(c *Collector) { c.dbSr = matcher.TRUE() },
		cycles: []func(t *testing.T, m sqlmock.Sqlmock){
			func(t *testing.T, m sqlmock.Sqlmock) {
				mockExpect(t, m, queryServerVersion(), dataVer140004ServerVersionNum)
				mockExpect(t, m, queryIsSuperUser(), dataVer140004IsSuperUserTrue)
				mockExpect(t, m, queryCanExecutePgLsDir(), dataVer140004IsSuperUserTrue)
				mockExpect(t, m, queryPGIsInRecovery(), dataVer140004PGIsInRecoveryTrue)
				mockExpect(t, m, querySettingsMaxConnections(), dataVer140004SettingsMaxConnections)
				mockExpect(t, m, querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld)
				expectSuperuserStandbyCycle(t, m, nil)
				mockExpect(t, m, queryBloat(false), dataVer140004Bloat)
				mockExpect(t, m, queryColumnsStats(false), dataVer140004ColumnsStats)
			},
			func(t *testing.T, m sqlmock.Sqlmock) {
				expectSuperuserStandbyCycle(t, m, scaleBumps(manifestCounterBumps, 1))
			},
			func(t *testing.T, m sqlmock.Sqlmock) {
				expectSuperuserStandbyCycle(t, m, scaleBumps(manifestCounterBumps, 2))
			},
		},
	},
	"regular user on a primary": {
		cycles: []func(t *testing.T, m sqlmock.Sqlmock){
			func(t *testing.T, m sqlmock.Sqlmock) {
				notInRecovery := []byte(" pg_is_in_recovery\n-------------------\n f\n")
				mockExpect(t, m, queryServerVersion(), dataVer140004ServerVersionNum)
				mockExpect(t, m, queryIsSuperUser(), dataVer140004IsSuperUserFalse)
				mockExpect(t, m, queryCanExecutePgLsDir(), dataVer140004IsSuperUserFalse)
				mockExpect(t, m, queryPGIsInRecovery(), notInRecovery)
				mockExpect(t, m, querySettingsMaxConnections(), dataVer140004SettingsMaxConnections)
				mockExpect(t, m, querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld)

				mockExpect(t, m, queryServerCurrentConnectionsUsed(), dataVer140004ServerCurrentConnections)
				mockExpect(t, m, queryServerConnectionsState(), dataVer140004ServerConnectionsState)
				mockExpect(t, m, queryCheckpoints(140004), dataVer140004Checkpoints)
				mockExpect(t, m, queryServerUptime(), dataVer140004ServerUptime)
				mockExpect(t, m, queryTXIDWraparound(), dataVer140004TXIDWraparound)
				mockExpect(t, m, queryWALWrites(140004), dataVer140004WALWrites)
				mockExpect(t, m, queryCatalogRelations(), dataVer140004CatalogRelations)
				mockExpect(t, m, queryAutovacuumWorkers(), dataVer140004AutovacuumWorkers)
				mockExpect(t, m, queryXactQueryRunningTime(), dataVer140004XactQueryRunningTime)

				mockExpect(t, m, queryReplicationStandbyAppDelta(140004), dataVer140004ReplStandbyAppDelta)
				mockExpect(t, m, queryReplicationStandbyAppLag(), dataVer140004ReplStandbyAppLag)

				mockExpect(t, m, queryDatabaseStats(), dataVer140004DatabaseStats)
				mockExpect(t, m, queryDatabaseSize(140004), dataVer140004DatabaseSize)
				mockExpect(t, m, queryDatabaseLocks(), dataVer140004DatabaseLocks)

				mockExpect(t, m, queryStatUserTables(false), dataVer140004StatUserTablesDBPostgres)
				mockExpect(t, m, queryStatIOUserTables(false), dataVer140004StatIOUserTablesDBPostgres)
				mockExpect(t, m, queryStatUserIndexes(false), dataVer140004StatUserIndexesDBPostgres)
				mockExpect(t, m, queryBloat(false), dataVer140004Bloat)
				mockExpect(t, m, queryColumnsStats(false), dataVer140004ColumnsStats)
			},
		},
	},
}

// manifestCounterBumps advances counters after the first cycle so that delta-derived values (ratios) are non-zero,
// and fills values the first cycle lacks (vacuum timestamps, TOAST I/O) so their charts appear. Keys: fixture name,
// row key (first column value), column increments. An empty fixture value is set to the increment.
var manifestCounterBumps = map[string]map[string]map[string]int64{
	"database_stats": {
		"postgres": {
			"xact_commit": 100, "xact_rollback": 3, "blks_read_bytes": 8192, "blks_hit_bytes": 81920,
			"tup_returned": 1000, "tup_fetched": 250, "tup_inserted": 10, "tup_updated": 20, "tup_deleted": 5,
			"temp_files": 2, "temp_bytes": 16384, "deadlocks": 1,
		},
	},
	"stat_user_tables": {
		"postgres": {
			"seq_scan": 3, "seq_tup_read": 300, "n_tup_upd": 100, "n_tup_hot_upd": 40, "n_tup_ins": 7,
			"last_autovacuum": 60, "last_autoanalyze": 30,
		},
	},
	"statio_user_tables": {
		"1003": {
			"heap_blks_read_bytes": 8192, "heap_blks_hit_bytes": 24576, "idx_blks_read_bytes": 8192,
			"idx_blks_hit_bytes": 8192, "toast_blks_read_bytes": 8192, "toast_blks_hit_bytes": 16384,
			"tidx_blks_read_bytes": 8192, "tidx_blks_hit_bytes": 8192,
		},
	},
}

func scaleBumps(bumps map[string]map[string]map[string]int64, n int64) map[string]map[string]map[string]int64 {
	out := make(map[string]map[string]map[string]int64, len(bumps))
	for fixture, rows := range bumps {
		out[fixture] = make(map[string]map[string]int64, len(rows))
		for row, cols := range rows {
			out[fixture][row] = make(map[string]int64, len(cols))
			for col, d := range cols {
				out[fixture][row][col] = d * n
			}
		}
	}
	return out
}

func expectSuperuserStandbyCycle(t *testing.T, m sqlmock.Sqlmock, bumps map[string]map[string]map[string]int64) {
	mockExpect(t, m, queryServerCurrentConnectionsUsed(), dataVer140004ServerCurrentConnections)
	mockExpect(t, m, queryServerConnectionsState(), dataVer140004ServerConnectionsState)
	mockExpect(t, m, queryCheckpoints(140004), dataVer140004Checkpoints)
	mockExpect(t, m, queryServerUptime(), dataVer140004ServerUptime)
	mockExpect(t, m, queryTXIDWraparound(), dataVer140004TXIDWraparound)
	mockExpect(t, m, queryWALWrites(140004), dataVer140004WALWrites)
	mockExpect(t, m, queryCatalogRelations(), dataVer140004CatalogRelations)
	mockExpect(t, m, queryAutovacuumWorkers(), dataVer140004AutovacuumWorkers)
	mockExpect(t, m, queryXactQueryRunningTime(), dataVer140004XactQueryRunningTime)

	mockExpect(t, m, queryWALFiles(140004), dataVer140004WALFiles)
	mockExpect(t, m, queryWALArchiveFiles(140004), dataVer140004WALArchiveFiles)

	mockExpect(t, m, queryReplicationStandbyAppDelta(140004), dataVer140004ReplStandbyAppDelta)
	mockExpect(t, m, queryReplicationStandbyAppLag(), dataVer140004ReplStandbyAppLag)
	mockExpect(t, m, queryReplicationSlotFiles(140004), dataVer140004ReplSlotFiles)

	mockExpect(t, m, queryDatabaseStats(), bumpFixture(t, dataVer140004DatabaseStats, bumps["database_stats"]))
	mockExpect(t, m, queryDatabaseSize(140004), dataVer140004DatabaseSize)
	mockExpect(t, m, queryDatabaseConflicts(), dataVer140004DatabaseConflicts)
	mockExpect(t, m, queryDatabaseLocks(), dataVer140004DatabaseLocks)

	mockExpect(t, m, queryQueryableDatabaseList(), dataVer140004QueryableDatabaseList)
	mockExpect(t, m, queryStatUserTables(false), bumpFixture(t, dataVer140004StatUserTablesDBPostgres, bumps["stat_user_tables"]))
	mockExpect(t, m, queryStatIOUserTables(false), bumpFixture(t, dataVer140004StatIOUserTablesDBPostgres, bumps["statio_user_tables"]))
	mockExpect(t, m, queryStatUserIndexes(false), dataVer140004StatUserIndexesDBPostgres)
}

// bumpFixture adds increments to integer columns of the rows whose first column equals the row key.
func bumpFixture(t *testing.T, data []byte, bumps map[string]map[string]int64) []byte {
	if len(bumps) == 0 {
		return data
	}
	var out bytes.Buffer
	var header []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "---") {
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}
		parts := strings.Split(s, "|")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		if header == nil {
			header = parts
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}
		if inc, ok := bumps[parts[0]]; ok {
			for i, col := range header {
				d, ok := inc[col]
				if !ok {
					continue
				}
				if parts[i] == "" {
					parts[i] = strconv.FormatInt(d, 10)
					continue
				}
				v, err := strconv.ParseInt(parts[i], 10, 64)
				require.NoError(t, err, "column %s", col)
				parts[i] = strconv.FormatInt(v+d, 10)
			}
		}
		out.WriteString(strings.Join(parts, " | "))
		out.WriteByte('\n')
	}
	return out.Bytes()
}

// marshalManifest writes one chart per line so the golden stays reviewable in diffs.
func marshalManifest(t *testing.T, manifest map[string][][]manifestChart) []byte {
	var buf bytes.Buffer
	buf.WriteString("{\n")
	for i, name := range slices.Sorted(maps.Keys(manifest)) {
		key, err := json.Marshal(name)
		require.NoError(t, err)
		fmt.Fprintf(&buf, "  %s: [\n", key)
		cycles := manifest[name]
		for j, charts := range cycles {
			buf.WriteString("    [\n")
			for k, chart := range charts {
				line, err := json.Marshal(chart)
				require.NoError(t, err)
				buf.WriteString("      ")
				buf.Write(line)
				if k < len(charts)-1 {
					buf.WriteByte(',')
				}
				buf.WriteByte('\n')
			}
			buf.WriteString("    ]")
			if j < len(cycles)-1 {
				buf.WriteByte(',')
			}
			buf.WriteByte('\n')
		}
		buf.WriteString("  ]")
		if i < len(manifest)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteString("}\n")
	return buf.Bytes()
}

func readManifestGolden(t *testing.T) map[string][][]manifestChart {
	data, err := os.ReadFile(v1ManifestPath)
	require.NoError(t, err)
	var golden map[string][][]manifestChart
	require.NoError(t, json.Unmarshal(data, &golden))
	return golden
}

func runManifestScenario(t *testing.T, sc manifestScenario, collectCycle func(t *testing.T, c *Collector) []manifestChart) [][]manifestChart {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	collr := New()
	collr.db = db
	collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
	require.NoError(t, collr.Init(context.Background()))
	defer collr.Cleanup(context.Background())
	if sc.setup != nil {
		sc.setup(collr)
	}

	var cycles [][]manifestChart
	for _, expect := range sc.cycles {
		expect(t, mock)
		charts := collectCycle(t, collr)
		sortManifestCharts(charts)
		cycles = append(cycles, charts)
	}
	require.NoError(t, mock.ExpectationsWereMet())
	return cycles
}
