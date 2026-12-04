// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"bufio"
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataVer140004ServerVersionNum, _           = os.ReadFile("testdata/v14.4/server_version_num.txt")
	dataVer140004IsSuperUserFalse, _           = os.ReadFile("testdata/v14.4/is_super_user-false.txt")
	dataVer140004IsSuperUserTrue, _            = os.ReadFile("testdata/v14.4/is_super_user-true.txt")
	dataVer140004PGIsInRecoveryTrue, _         = os.ReadFile("testdata/v14.4/pg_is_in_recovery-true.txt")
	dataVer140004SettingsMaxConnections, _     = os.ReadFile("testdata/v14.4/settings_max_connections.txt")
	dataVer140004SettingsMaxLocksHeld, _       = os.ReadFile("testdata/v14.4/settings_max_locks_held.txt")
	dataVer140004ServerCurrentConnections, _   = os.ReadFile("testdata/v14.4/server_current_connections.txt")
	dataVer140004ServerConnectionsState, _     = os.ReadFile("testdata/v14.4/server_connections_state.txt")
	dataVer140004Checkpoints, _                = os.ReadFile("testdata/v14.4/checkpoints.txt")
	dataVer140004ServerUptime, _               = os.ReadFile("testdata/v14.4/uptime.txt")
	dataVer140004TXIDWraparound, _             = os.ReadFile("testdata/v14.4/txid_wraparound.txt")
	dataVer140004WALWrites, _                  = os.ReadFile("testdata/v14.4/wal_writes.txt")
	dataVer140004WALFiles, _                   = os.ReadFile("testdata/v14.4/wal_files.txt")
	dataVer140004WALArchiveFiles, _            = os.ReadFile("testdata/v14.4/wal_archive_files.txt")
	dataVer140004CatalogRelations, _           = os.ReadFile("testdata/v14.4/catalog_relations.txt")
	dataVer140004AutovacuumWorkers, _          = os.ReadFile("testdata/v14.4/autovacuum_workers.txt")
	dataVer140004XactQueryRunningTime, _       = os.ReadFile("testdata/v14.4/xact_query_running_time.txt")
	dataVer140004ActiveSessions, _             = os.ReadFile("testdata/v14.4/active_sessions.txt")
	dataVer140004ReplStandbyAppDelta, _        = os.ReadFile("testdata/v14.4/replication_standby_app_wal_delta.txt")
	dataVer140004ReplStandbyAppLag, _          = os.ReadFile("testdata/v14.4/replication_standby_app_wal_lag.txt")
	dataVer140004ReplSlotFiles, _              = os.ReadFile("testdata/v14.4/replication_slot_files.txt")
	dataVer140004DatabaseStats, _              = os.ReadFile("testdata/v14.4/database_stats.txt")
	dataVer140004DatabaseSize, _               = os.ReadFile("testdata/v14.4/database_size.txt")
	dataVer140004DatabaseConflicts, _          = os.ReadFile("testdata/v14.4/database_conflicts.txt")
	dataVer140004DatabaseLocks, _              = os.ReadFile("testdata/v14.4/database_locks.txt")
	dataVer140004QueryableDatabaseList, _      = os.ReadFile("testdata/v14.4/queryable_database_list.txt")
	dataVer140004StatUserTablesDBPostgres, _   = os.ReadFile("testdata/v14.4/stat_user_tables_db_postgres.txt")
	dataVer140004StatIOUserTablesDBPostgres, _ = os.ReadFile("testdata/v14.4/statio_user_tables_db_postgres.txt")
	dataVer140004StatUserIndexesDBPostgres, _  = os.ReadFile("testdata/v14.4/stat_user_indexes_db_postgres.txt")
	dataVer140004Bloat, _                      = os.ReadFile("testdata/v14.4/bloat_tables.txt")
	dataVer140004ColumnsStats, _               = os.ReadFile("testdata/v14.4/table_columns_stats.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":                          dataConfigJSON,
		"dataConfigYAML":                          dataConfigYAML,
		"dataVer140004ServerVersionNum":           dataVer140004ServerVersionNum,
		"dataVer140004IsSuperUserFalse":           dataVer140004IsSuperUserFalse,
		"dataVer140004IsSuperUserTrue":            dataVer140004IsSuperUserTrue,
		"dataVer140004PGIsInRecoveryTrue":         dataVer140004PGIsInRecoveryTrue,
		"dataVer140004SettingsMaxConnections":     dataVer140004SettingsMaxConnections,
		"dataVer140004SettingsMaxLocksHeld":       dataVer140004SettingsMaxLocksHeld,
		"dataVer140004ServerCurrentConnections":   dataVer140004ServerCurrentConnections,
		"dataVer140004ServerConnectionsState":     dataVer140004ServerConnectionsState,
		"dataVer140004Checkpoints":                dataVer140004Checkpoints,
		"dataVer140004ServerUptime":               dataVer140004ServerUptime,
		"dataVer140004TXIDWraparound":             dataVer140004TXIDWraparound,
		"dataVer140004WALWrites":                  dataVer140004WALWrites,
		"dataVer140004WALFiles":                   dataVer140004WALFiles,
		"dataVer140004WALArchiveFiles":            dataVer140004WALArchiveFiles,
		"dataVer140004CatalogRelations":           dataVer140004CatalogRelations,
		"dataVer140004AutovacuumWorkers":          dataVer140004AutovacuumWorkers,
		"dataVer140004XactQueryRunningTime":       dataVer140004XactQueryRunningTime,
		"dataVer140004ActiveSessions":             dataVer140004ActiveSessions,
		"dataV14004ReplStandbyAppDelta":           dataVer140004ReplStandbyAppDelta,
		"dataV14004ReplStandbyAppLag":             dataVer140004ReplStandbyAppLag,
		"dataVer140004ReplSlotFiles":              dataVer140004ReplSlotFiles,
		"dataVer140004DatabaseStats":              dataVer140004DatabaseStats,
		"dataVer140004DatabaseSize":               dataVer140004DatabaseSize,
		"dataVer140004DatabaseConflicts":          dataVer140004DatabaseConflicts,
		"dataVer140004DatabaseLocks":              dataVer140004DatabaseLocks,
		"dataVer140004QueryableDatabaseList":      dataVer140004QueryableDatabaseList,
		"dataVer140004StatUserTablesDBPostgres":   dataVer140004StatUserTablesDBPostgres,
		"dataVer140004StatIOUserTablesDBPostgres": dataVer140004StatIOUserTablesDBPostgres,
		"dataVer140004StatUserIndexesDBPostgres":  dataVer140004StatUserIndexesDBPostgres,
		"dataVer140004Bloat":                      dataVer140004Bloat,
		"dataVer140004ColumnsStats":               dataVer140004ColumnsStats,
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
			config:   Config{DSN: ""},
		},
		"Fail on a non-finite transaction duration bound": {
			wantFail: true,
			config:   Config{DSN: "dbname=test", XactTimeHistogram: []float64{math.NaN()}},
		},
		"Fail on a non-finite query duration bound": {
			wantFail: true,
			config:   Config{DSN: "dbname=test", QueryTimeHistogram: []float64{math.Inf(1)}},
		},
		"Fail on invalid Azure AD configuration": {
			wantFail: true,
			config: Config{
				DSN: "postgresql://netdata@127.0.0.1:5432/postgres",
				CloudAuth: cloudauth.Config{
					Provider: cloudauth.ProviderAzureAD,
					AzureAD: &cloudauth.AzureADAuthConfig{
						Mode: "service_principal",
						ModeServicePrincipal: &cloudauth.AzureADModeServicePrincipalConfig{
							TenantID: "tenant-id",
							ClientID: "client-id",
							// Missing client_secret.
						},
					},
				},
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

func TestCollector_Init_AzureADInitializesTokenProvider(t *testing.T) {
	c := New()
	c.CloudAuth = cloudauth.Config{
		Provider: cloudauth.ProviderAzureAD,
		AzureAD: &cloudauth.AzureADAuthConfig{
			Mode: cloudauth.AzureADAuthModeServicePrincipal,
			ModeServicePrincipal: &cloudauth.AzureADModeServicePrincipalConfig{
				TenantID:     "tenant-id",
				ClientID:     "client-id",
				ClientSecret: "client-secret",
			},
		},
	}

	require.NoError(t, c.Init(context.Background()))
	defer c.Cleanup(context.Background())
	assert.NotNil(t, c.azureTokenProvider)
	// The Function pool authenticates with the same token provider; creating it does not dial or fetch a token.
	require.NotNil(t, c.functionDB)
	assert.Zero(t, c.functionDB.Stats().OpenConnections)
}

func TestArtifacts(t *testing.T) {
	collr := New()
	require.NoError(t, collr.Init(context.Background()))
	defer collr.Cleanup(context.Background())
	templateYAML := collr.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, templateYAML)

	spec, err := charttpl.DecodeYAML([]byte(templateYAML))
	require.NoError(t, err)
	require.NoError(t, spec.Validate())
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/postgres.conf")
	require.NoError(t, err)

	assert.NoError(t, collecttest.CheckMetadataDocumentsChartTemplate(metadata, templateYAML, nil))

	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, templateYAML)
	// Alert lookups and expressions must read documented dimensions or template variables. The alerts' display
	// units are written in a different style than metadata.yaml ("%" against "percentage"), so units are not compared.
	err = collecttest.CheckHealthAlertsMatchMetadataWith(health, metadata, collecttest.HealthAlertsCheck{ChartTemplate: templateYAML})
	if err != nil {
		for _, problem := range strings.Split(err.Error(), "\n") {
			if !strings.Contains(problem, ": units ") {
				t.Errorf("health alerts do not match metadata.yaml: %s", problem)
			}
		}
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		prepareMock func(*testing.T, *Collector, sqlmock.Sqlmock)
		wantFail    bool
	}{
		"Success when all queries are successful (v14.4)": {
			wantFail: false,
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				collr.dbSr = matcher.TRUE()

				mockExpect(t, m, queryServerVersion(), dataVer140004ServerVersionNum)
				mockExpect(t, m, queryIsSuperUser(), dataVer140004IsSuperUserTrue)
				mockExpect(t, m, queryCanExecutePgLsDir(), dataVer140004IsSuperUserTrue)
				mockExpect(t, m, queryPGIsInRecovery(), dataVer140004PGIsInRecoveryTrue)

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
				mockExpect(t, m, queryActiveSessions(), dataVer140004ActiveSessions)

				mockExpect(t, m, queryWALFiles(140004), dataVer140004WALFiles)
				mockExpect(t, m, queryWALArchiveFiles(140004), dataVer140004WALArchiveFiles)

				mockExpect(t, m, queryReplicationStandbyAppDelta(140004), dataVer140004ReplStandbyAppDelta)
				mockExpect(t, m, queryReplicationStandbyAppLag(), dataVer140004ReplStandbyAppLag)
				mockExpect(t, m, queryReplicationSlotFiles(140004), dataVer140004ReplSlotFiles)

				mockExpect(t, m, queryDatabaseStats(), dataVer140004DatabaseStats)
				mockExpect(t, m, queryDatabaseSize(140004), dataVer140004DatabaseSize)
				mockExpect(t, m, queryDatabaseConflicts(), dataVer140004DatabaseConflicts)
				mockExpect(t, m, queryDatabaseLocks(), dataVer140004DatabaseLocks)

				mockExpect(t, m, queryQueryableDatabaseList(), dataVer140004QueryableDatabaseList)
				mockExpect(t, m, queryStatUserTables(false), dataVer140004StatUserTablesDBPostgres)
				mockExpect(t, m, queryStatIOUserTables(false), dataVer140004StatIOUserTablesDBPostgres)
				mockExpect(t, m, queryStatUserIndexes(false), dataVer140004StatUserIndexesDBPostgres)
				mockExpect(t, m, queryBloat(false), dataVer140004Bloat)
				mockExpect(t, m, queryColumnsStats(false), dataVer140004ColumnsStats)
			},
		},
		"Fail when the second query unsuccessful (v14.4)": {
			wantFail: true,
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				mockExpect(t, m, queryServerVersion(), dataVer140004ServerVersionNum)
				mockExpect(t, m, queryIsSuperUser(), dataVer140004IsSuperUserTrue)
				mockExpect(t, m, queryCanExecutePgLsDir(), dataVer140004IsSuperUserTrue)
				mockExpect(t, m, queryPGIsInRecovery(), dataVer140004PGIsInRecoveryTrue)

				mockExpect(t, m, querySettingsMaxConnections(), dataVer140004ServerVersionNum)
				mockExpect(t, m, querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld)

				mockExpect(t, m, queryServerCurrentConnectionsUsed(), dataVer140004ServerCurrentConnections)
				mockExpectErr(m, queryServerConnectionsState())
			},
		},
		"Fail when querying the database version returns an error": {
			wantFail: true,
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				mockExpectErr(m, queryServerVersion())
			},
		},
		"Fail when querying settings max connection returns an error": {
			wantFail: true,
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				mockExpect(t, m, queryServerVersion(), dataVer140004ServerVersionNum)
				mockExpect(t, m, queryIsSuperUser(), dataVer140004IsSuperUserTrue)
				mockExpect(t, m, queryCanExecutePgLsDir(), dataVer140004IsSuperUserTrue)
				mockExpect(t, m, queryPGIsInRecovery(), dataVer140004PGIsInRecoveryTrue)

				mockExpectErr(m, querySettingsMaxConnections())
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(
				sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual),
			)
			require.NoError(t, err)

			collr := New()
			collr.db = db
			collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
			defer func() { _ = db.Close() }()

			require.NoError(t, collr.Init(context.Background()))

			test.prepareMock(t, collr, mock)

			if test.wantFail {
				assert.Error(t, collr.Check(context.Background()))
			} else {
				assert.NoError(t, collr.Check(context.Background()))
				assert.Empty(t, committedSeries(collr), "Check must not write the metric store")
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	type testCaseStep struct {
		prepareMock func(*testing.T, *Collector, sqlmock.Sqlmock)
		check       func(*testing.T, *Collector)
	}
	tests := map[string][]testCaseStep{
		"Success on all queries, collect all dbs (v14.4)": {
			{
				prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
					collr.dbSr = matcher.TRUE()
					mockExpect(t, m, queryServerVersion(), dataVer140004ServerVersionNum)
					mockExpect(t, m, queryIsSuperUser(), dataVer140004IsSuperUserTrue)
					mockExpect(t, m, queryCanExecutePgLsDir(), dataVer140004IsSuperUserTrue)
					mockExpect(t, m, queryPGIsInRecovery(), dataVer140004PGIsInRecoveryTrue)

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
					mockExpect(t, m, queryActiveSessions(), dataVer140004ActiveSessions)

					mockExpect(t, m, queryWALFiles(140004), dataVer140004WALFiles)
					mockExpect(t, m, queryWALArchiveFiles(140004), dataVer140004WALArchiveFiles)

					mockExpect(t, m, queryReplicationStandbyAppDelta(140004), dataVer140004ReplStandbyAppDelta)
					mockExpect(t, m, queryReplicationStandbyAppLag(), dataVer140004ReplStandbyAppLag)
					mockExpect(t, m, queryReplicationSlotFiles(140004), dataVer140004ReplSlotFiles)

					mockExpect(t, m, queryDatabaseStats(), dataVer140004DatabaseStats)
					mockExpect(t, m, queryDatabaseSize(140004), dataVer140004DatabaseSize)
					mockExpect(t, m, queryDatabaseConflicts(), dataVer140004DatabaseConflicts)
					mockExpect(t, m, queryDatabaseLocks(), dataVer140004DatabaseLocks)

					mockExpect(t, m, queryQueryableDatabaseList(), dataVer140004QueryableDatabaseList)
					mockExpect(t, m, queryStatUserTables(false), dataVer140004StatUserTablesDBPostgres)
					mockExpect(t, m, queryStatIOUserTables(false), dataVer140004StatIOUserTablesDBPostgres)
					mockExpect(t, m, queryStatUserIndexes(false), dataVer140004StatUserIndexesDBPostgres)
					mockExpect(t, m, queryBloat(false), dataVer140004Bloat)
					mockExpect(t, m, queryColumnsStats(false), dataVer140004ColumnsStats)
					expectStatementsNotInstalled(t, m)
				},
				check: func(t *testing.T, collr *Collector) {
					require.NoError(t, collectCycle(t, collr))

					expected := map[string]float64{
						"active_sessions_buffer":                                                 0,
						"active_sessions_client":                                                 1,
						"active_sessions_cpu":                                                    2,
						"active_sessions_extension":                                              0,
						"active_sessions_io":                                                     1,
						"active_sessions_ipc":                                                    1,
						"active_sessions_lock":                                                   3,
						"active_sessions_lwlock":                                                 1,
						"active_sessions_other":                                                  0,
						"active_sessions_timeout":                                                0,
						"autovacuum_analyze":                                                     0,
						"autovacuum_brin_summarize":                                              0,
						"autovacuum_vacuum":                                                      0,
						"autovacuum_vacuum_analyze":                                              0,
						"autovacuum_vacuum_freeze":                                               0,
						"buffers_alloc":                                                          2.7295744e+07,
						"buffers_backend":                                                        0,
						"buffers_backend_fsync":                                                  0,
						"buffers_checkpoint":                                                     32768,
						"buffers_clean":                                                          0,
						"catalog_relkind_I_count":                                                0,
						"catalog_relkind_I_size":                                                 0,
						"catalog_relkind_S_count":                                                0,
						"catalog_relkind_S_size":                                                 0,
						"catalog_relkind_c_count":                                                0,
						"catalog_relkind_c_size":                                                 0,
						"catalog_relkind_f_count":                                                0,
						"catalog_relkind_f_size":                                                 0,
						"catalog_relkind_i_count":                                                155,
						"catalog_relkind_i_size":                                                 3.678208e+06,
						"catalog_relkind_m_count":                                                0,
						"catalog_relkind_m_size":                                                 0,
						"catalog_relkind_p_count":                                                0,
						"catalog_relkind_p_size":                                                 0,
						"catalog_relkind_r_count":                                                66,
						"catalog_relkind_r_size":                                                 3.424256e+06,
						"catalog_relkind_t_count":                                                38,
						"catalog_relkind_t_size":                                                 548864,
						"catalog_relkind_v_count":                                                137,
						"catalog_relkind_v_size":                                                 0,
						"checkpoint_sync_time":                                                   47,
						"checkpoint_write_time":                                                  167,
						"checkpoints_req":                                                        16,
						"checkpoints_timed":                                                      1814,
						"databases_count":                                                        2,
						"db_active_sessions_buffer{database=\"postgres\"}":                       0,
						"db_active_sessions_buffer{database=\"production\"}":                     0,
						"db_active_sessions_client{database=\"postgres\"}":                       0,
						"db_active_sessions_client{database=\"production\"}":                     1,
						"db_active_sessions_cpu{database=\"postgres\"}":                          2,
						"db_active_sessions_cpu{database=\"production\"}":                        0,
						"db_active_sessions_extension{database=\"postgres\"}":                    0,
						"db_active_sessions_extension{database=\"production\"}":                  0,
						"db_active_sessions_io{database=\"postgres\"}":                           1,
						"db_active_sessions_io{database=\"production\"}":                         0,
						"db_active_sessions_ipc{database=\"postgres\"}":                          0,
						"db_active_sessions_ipc{database=\"production\"}":                        0,
						"db_active_sessions_lock{database=\"postgres\"}":                         3,
						"db_active_sessions_lock{database=\"production\"}":                       0,
						"db_active_sessions_lwlock{database=\"postgres\"}":                       0,
						"db_active_sessions_lwlock{database=\"production\"}":                     1,
						"db_active_sessions_other{database=\"postgres\"}":                        0,
						"db_active_sessions_other{database=\"production\"}":                      0,
						"db_active_sessions_timeout{database=\"postgres\"}":                      0,
						"db_active_sessions_timeout{database=\"production\"}":                    0,
						"db_blks_hit{database=\"postgres\"}":                                     1.221125e+06,
						"db_blks_hit{database=\"production\"}":                                   0,
						"db_blks_read_perc{database=\"postgres\"}":                               0,
						"db_blks_read_perc{database=\"production\"}":                             0,
						"db_blks_read{database=\"postgres\"}":                                    3252,
						"db_blks_read{database=\"production\"}":                                  0,
						"db_confl_bufferpin{database=\"postgres\"}":                              0,
						"db_confl_bufferpin{database=\"production\"}":                            0,
						"db_confl_deadlock{database=\"postgres\"}":                               0,
						"db_confl_deadlock{database=\"production\"}":                             0,
						"db_confl_lock{database=\"postgres\"}":                                   0,
						"db_confl_lock{database=\"production\"}":                                 0,
						"db_confl_snapshot{database=\"postgres\"}":                               0,
						"db_confl_snapshot{database=\"production\"}":                             0,
						"db_confl_tablespace{database=\"postgres\"}":                             0,
						"db_confl_tablespace{database=\"production\"}":                           0,
						"db_conflicts{database=\"postgres\"}":                                    0,
						"db_conflicts{database=\"production\"}":                                  0,
						"db_deadlocks{database=\"postgres\"}":                                    0,
						"db_deadlocks{database=\"production\"}":                                  0,
						"db_lock_mode_AccessExclusiveLock_awaited{database=\"postgres\"}":        0,
						"db_lock_mode_AccessExclusiveLock_awaited{database=\"production\"}":      0,
						"db_lock_mode_AccessExclusiveLock_held{database=\"postgres\"}":           0,
						"db_lock_mode_AccessExclusiveLock_held{database=\"production\"}":         0,
						"db_lock_mode_AccessShareLock_awaited{database=\"postgres\"}":            0,
						"db_lock_mode_AccessShareLock_awaited{database=\"production\"}":          0,
						"db_lock_mode_AccessShareLock_held{database=\"postgres\"}":               99,
						"db_lock_mode_AccessShareLock_held{database=\"production\"}":             0,
						"db_lock_mode_ExclusiveLock_awaited{database=\"postgres\"}":              0,
						"db_lock_mode_ExclusiveLock_awaited{database=\"production\"}":            0,
						"db_lock_mode_ExclusiveLock_held{database=\"postgres\"}":                 0,
						"db_lock_mode_ExclusiveLock_held{database=\"production\"}":               0,
						"db_lock_mode_RowExclusiveLock_awaited{database=\"postgres\"}":           0,
						"db_lock_mode_RowExclusiveLock_awaited{database=\"production\"}":         0,
						"db_lock_mode_RowExclusiveLock_held{database=\"postgres\"}":              99,
						"db_lock_mode_RowExclusiveLock_held{database=\"production\"}":            0,
						"db_lock_mode_RowShareLock_awaited{database=\"postgres\"}":               0,
						"db_lock_mode_RowShareLock_awaited{database=\"production\"}":             0,
						"db_lock_mode_RowShareLock_held{database=\"postgres\"}":                  99,
						"db_lock_mode_RowShareLock_held{database=\"production\"}":                0,
						"db_lock_mode_ShareLock_awaited{database=\"postgres\"}":                  0,
						"db_lock_mode_ShareLock_awaited{database=\"production\"}":                99,
						"db_lock_mode_ShareLock_held{database=\"postgres\"}":                     0,
						"db_lock_mode_ShareLock_held{database=\"production\"}":                   0,
						"db_lock_mode_ShareRowExclusiveLock_awaited{database=\"postgres\"}":      0,
						"db_lock_mode_ShareRowExclusiveLock_awaited{database=\"production\"}":    0,
						"db_lock_mode_ShareRowExclusiveLock_held{database=\"postgres\"}":         0,
						"db_lock_mode_ShareRowExclusiveLock_held{database=\"production\"}":       0,
						"db_lock_mode_ShareUpdateExclusiveLock_awaited{database=\"postgres\"}":   0,
						"db_lock_mode_ShareUpdateExclusiveLock_awaited{database=\"production\"}": 0,
						"db_lock_mode_ShareUpdateExclusiveLock_held{database=\"postgres\"}":      0,
						"db_lock_mode_ShareUpdateExclusiveLock_held{database=\"production\"}":    99,
						"db_numbackends_utilization{database=\"postgres\"}":                      10,
						"db_numbackends_utilization{database=\"production\"}":                    1,
						"db_numbackends{database=\"postgres\"}":                                  3,
						"db_numbackends{database=\"production\"}":                                1,
						"db_size{database=\"postgres\"}":                                         8.758051e+06,
						"db_size{database=\"production\"}":                                       8.602115e+06,
						"db_temp_bytes{database=\"postgres\"}":                                   0,
						"db_temp_bytes{database=\"production\"}":                                 0,
						"db_temp_files{database=\"postgres\"}":                                   0,
						"db_temp_files{database=\"production\"}":                                 0,
						"db_tup_deleted{database=\"postgres\"}":                                  0,
						"db_tup_deleted{database=\"production\"}":                                0,
						"db_tup_fetched_perc{database=\"postgres\"}":                             2,
						"db_tup_fetched_perc{database=\"production\"}":                           0,
						"db_tup_fetched{database=\"postgres\"}":                                  359833,
						"db_tup_fetched{database=\"production\"}":                                0,
						"db_tup_inserted{database=\"postgres\"}":                                 0,
						"db_tup_inserted{database=\"production\"}":                               0,
						"db_tup_returned{database=\"postgres\"}":                                 1.3207245e+07,
						"db_tup_returned{database=\"production\"}":                               0,
						"db_tup_updated{database=\"postgres\"}":                                  0,
						"db_tup_updated{database=\"production\"}":                                0,
						"db_xact_commit_perc{database=\"postgres\"}":                             0,
						"db_xact_commit_perc{database=\"production\"}":                           0,
						"db_xact_commit{database=\"postgres\"}":                                  1.43866e+06,
						"db_xact_commit{database=\"production\"}":                                0,
						"db_xact_rollback_perc{database=\"postgres\"}":                           0,
						"db_xact_rollback_perc{database=\"production\"}":                         0,
						"db_xact_rollback{database=\"postgres\"}":                                70,
						"db_xact_rollback{database=\"production\"}":                              0,
						"index_bloat_size_perc{database=\"postgres\",index=\"pgbench_accounts_pkey\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":                            0,
						"index_bloat_size{database=\"postgres\",index=\"pgbench_accounts_pkey\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":                                 0,
						"index_size{database=\"postgres\",index=\"myaccounts_email_key\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":                                            8192,
						"index_size{database=\"postgres\",index=\"myaccounts_email_key\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":                                              8192,
						"index_size{database=\"postgres\",index=\"myaccounts_pkey\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":                                                 8192,
						"index_size{database=\"postgres\",index=\"myaccounts_pkey\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":                                                   8192,
						"index_size{database=\"postgres\",index=\"myaccounts_username_key\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":                                         8192,
						"index_size{database=\"postgres\",index=\"myaccounts_username_key\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":                                           8192,
						"index_size{database=\"postgres\",index=\"pgbench_accounts_pkey\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":                                       1.12336896e+08,
						"index_size{database=\"postgres\",index=\"pgbench_branches_pkey\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":                                       16384,
						"index_size{database=\"postgres\",index=\"pgbench_tellers_pkey\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":                                         32768,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_email_key\",index_usage_status=\"unused\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":      1,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_email_key\",index_usage_status=\"unused\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":        1,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_email_key\",index_usage_status=\"used\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":        0,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_email_key\",index_usage_status=\"used\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":          0,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_pkey\",index_usage_status=\"unused\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":           1,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_pkey\",index_usage_status=\"unused\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":             1,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_pkey\",index_usage_status=\"used\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":             0,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_pkey\",index_usage_status=\"used\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":               0,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_username_key\",index_usage_status=\"unused\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":   1,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_username_key\",index_usage_status=\"unused\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":     1,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_username_key\",index_usage_status=\"used\",parent_table=\"\",schema=\"myschema\",table=\"myaccounts\"}":     0,
						"index_usage_status{database=\"postgres\",index=\"myaccounts_username_key\",index_usage_status=\"used\",parent_table=\"\",schema=\"public\",table=\"myaccounts\"}":       0,
						"index_usage_status{database=\"postgres\",index=\"pgbench_accounts_pkey\",index_usage_status=\"unused\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}": 0,
						"index_usage_status{database=\"postgres\",index=\"pgbench_accounts_pkey\",index_usage_status=\"used\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":   1,
						"index_usage_status{database=\"postgres\",index=\"pgbench_branches_pkey\",index_usage_status=\"unused\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}": 1,
						"index_usage_status{database=\"postgres\",index=\"pgbench_branches_pkey\",index_usage_status=\"used\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":   0,
						"index_usage_status{database=\"postgres\",index=\"pgbench_tellers_pkey\",index_usage_status=\"unused\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":   1,
						"index_usage_status{database=\"postgres\",index=\"pgbench_tellers_pkey\",index_usage_status=\"used\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":     0,
						"locks_utilization":                                                                                            6,
						"maxwritten_clean":                                                                                             0,
						"oldest_current_xid":                                                                                           9,
						"percent_towards_emergency_autovacuum":                                                                         0,
						"percent_towards_wraparound":                                                                                   0,
						"query_running_time_hist_bucket{le=\"0.1\"}":                                                                   1,
						"query_running_time_hist_bucket{le=\"0.5\"}":                                                                   0,
						"query_running_time_hist_bucket{le=\"1\"}":                                                                     0,
						"query_running_time_hist_bucket{le=\"2.5\"}":                                                                   0,
						"query_running_time_hist_bucket{le=\"5\"}":                                                                     0,
						"query_running_time_hist_bucket{le=\"10\"}":                                                                    0,
						"query_running_time_hist_bucket{le=\"+Inf\"}":                                                                  0,
						"query_running_time_hist_count":                                                                                1,
						"query_running_time_hist_sum":                                                                                  0,
						"repl_slot_replslot_files{slot=\"ocean\"}":                                                                     0,
						"repl_slot_replslot_wal_keep{slot=\"ocean\"}":                                                                  0,
						"repl_standby_app_wal_flush_lag_size{application=\"phys-standby2\"}":                                           0,
						"repl_standby_app_wal_flush_lag_size{application=\"walreceiver\"}":                                             2,
						"repl_standby_app_wal_flush_lag_time{application=\"phys-standby2\"}":                                           0,
						"repl_standby_app_wal_flush_lag_time{application=\"walreceiver\"}":                                             2,
						"repl_standby_app_wal_replay_lag_size{application=\"phys-standby2\"}":                                          0,
						"repl_standby_app_wal_replay_lag_size{application=\"walreceiver\"}":                                            2,
						"repl_standby_app_wal_replay_lag_time{application=\"phys-standby2\"}":                                          0,
						"repl_standby_app_wal_replay_lag_time{application=\"walreceiver\"}":                                            2,
						"repl_standby_app_wal_sent_lag_size{application=\"phys-standby2\"}":                                            0,
						"repl_standby_app_wal_sent_lag_size{application=\"walreceiver\"}":                                              2,
						"repl_standby_app_wal_write_lag_size{application=\"phys-standby2\"}":                                           0,
						"repl_standby_app_wal_write_lag_size{application=\"walreceiver\"}":                                             2,
						"repl_standby_app_wal_write_lag_time{application=\"phys-standby2\"}":                                           0,
						"repl_standby_app_wal_write_lag_time{application=\"walreceiver\"}":                                             2,
						"server_connections_available":                                                                                 97,
						"server_connections_state_active":                                                                              1,
						"server_connections_state_disabled":                                                                            1,
						"server_connections_state_fastpath_function_call":                                                              1,
						"server_connections_state_idle":                                                                                14,
						"server_connections_state_idle_in_transaction":                                                                 7,
						"server_connections_state_idle_in_transaction_aborted":                                                         1,
						"server_connections_used":                                                                                      3,
						"server_connections_utilization":                                                                               3,
						"server_uptime":                                                                                                499906,
						"table_bloat_size_perc{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":  1,
						"table_bloat_size{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":       9.863168e+06,
						"table_heap_blks_hit{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":    2.24484753408e+11,
						"table_heap_blks_hit{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":    3.04316416e+08,
						"table_heap_blks_hit{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":     0,
						"table_heap_blks_hit{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":     4.91937792e+08,
						"table_heap_blks_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":   1.803882668032e+12,
						"table_heap_blks_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":   5.07150336e+08,
						"table_heap_blks_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":    0,
						"table_heap_blks_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":    6.23828992e+08,
						"table_idx_blks_hit{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":     7.138635948032e+12,
						"table_idx_blks_hit{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":     1.01441536e+08,
						"table_idx_blks_hit{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":      0,
						"table_idx_blks_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":    9.73310976e+11,
						"table_idx_blks_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":    1.01425152e+08,
						"table_idx_blks_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":     1.01433344e+08,
						"table_idx_scan{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":         99955,
						"table_idx_scan{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":         0,
						"table_idx_scan{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":          0,
						"table_idx_scan{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":          0,
						"table_idx_tup_fetch{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":    99955,
						"table_idx_tup_fetch{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":    0,
						"table_idx_tup_fetch{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":     0,
						"table_idx_tup_fetch{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":     0,
						"table_last_analyze_ago{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}": 377149,
						"table_last_analyze_ago{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}": 377149,
						"table_last_analyze_ago{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":  377149,
						"table_last_analyze_ago{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":  377149,
						"table_last_vacuum_ago{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":  377149,
						"table_last_vacuum_ago{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":  371719,
						"table_last_vacuum_ago{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":   377149,
						"table_last_vacuum_ago{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":   371719,
						"table_n_dead_tup_perc{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":  16,
						"table_n_dead_tup_perc{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":  0,
						"table_n_dead_tup_perc{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":   0,
						"table_n_dead_tup_perc{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":   0,
						"table_n_dead_tup{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":       1.000048e+06,
						"table_n_dead_tup{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":       0,
						"table_n_dead_tup{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":        0,
						"table_n_dead_tup{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":        0,
						"table_n_live_tup{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":       5.000048e+06,
						"table_n_live_tup{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":       50,
						"table_n_live_tup{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":        0,
						"table_n_live_tup{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":        500,
						"table_n_tup_del{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":        0,
						"table_n_tup_del{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":        0,
						"table_n_tup_del{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":         0,
						"table_n_tup_del{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":         0,
						"table_n_tup_hot_upd{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":    0,
						"table_n_tup_hot_upd{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":    0,
						"table_n_tup_hot_upd{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":     0,
						"table_n_tup_hot_upd{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":     0,
						"table_n_tup_ins{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":        5e+06,
						"table_n_tup_ins{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":        50,
						"table_n_tup_ins{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":         0,
						"table_n_tup_ins{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":         500,
						"table_n_tup_upd{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":        0,
						"table_n_tup_upd{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":        0,
						"table_n_tup_upd{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":         0,
						"table_n_tup_upd{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":         0,
						"table_null_columns{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":      1,
						"table_seq_scan{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":         2,
						"table_seq_scan{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":         6,
						"table_seq_scan{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":          0,
						"table_seq_scan{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":          1,
						"table_seq_tup_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":     5e+06,
						"table_seq_tup_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":     300,
						"table_seq_tup_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":      0,
						"table_seq_tup_read{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":      500,
						"table_total_size{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_accounts\"}":       7.84031744e+08,
						"table_total_size{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_branches\"}":       57344,
						"table_total_size{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_history\"}":        0,
						"table_total_size{database=\"postgres\",parent_table=\"\",schema=\"public\",table=\"pgbench_tellers\"}":        90112,
						"transaction_running_time_hist_bucket{le=\"0.1\"}":                                                             1,
						"transaction_running_time_hist_bucket{le=\"0.5\"}":                                                             0,
						"transaction_running_time_hist_bucket{le=\"1\"}":                                                               0,
						"transaction_running_time_hist_bucket{le=\"2.5\"}":                                                             0,
						"transaction_running_time_hist_bucket{le=\"5\"}":                                                               0,
						"transaction_running_time_hist_bucket{le=\"10\"}":                                                              0,
						"transaction_running_time_hist_bucket{le=\"+Inf\"}":                                                            7,
						"transaction_running_time_hist_count":                                                                          8,
						"transaction_running_time_hist_sum":                                                                            4022.747327,
						"wal_archive_files_done_count":                                                                                 1,
						"wal_archive_files_ready_count":                                                                                1,
						"wal_recycled_files":                                                                                           0,
						"wal_writes":                                                                                                   2.4103144e+07,
						"wal_written_files":                                                                                            1,
					}

					assert.Equal(t, expected, committedSeries(collr))
				},
			},
		},
		"Fail when querying the database version returns an error": {
			{
				prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
					mockExpectErr(m, queryServerVersion())
				},
				check: func(t *testing.T, collr *Collector) {
					assert.Error(t, collectCycle(t, collr))
					assert.Empty(t, committedSeries(collr))
				},
			},
		},
		"Fail when querying settings max connections returns an error": {
			{
				prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
					mockExpect(t, m, queryServerVersion(), dataVer140004ServerVersionNum)
					mockExpect(t, m, queryIsSuperUser(), dataVer140004IsSuperUserTrue)
					mockExpect(t, m, queryCanExecutePgLsDir(), dataVer140004IsSuperUserTrue)
					mockExpect(t, m, queryPGIsInRecovery(), dataVer140004PGIsInRecoveryTrue)

					mockExpectErr(m, querySettingsMaxConnections())
				},
				check: func(t *testing.T, collr *Collector) {
					assert.Error(t, collectCycle(t, collr))
					assert.Empty(t, committedSeries(collr))
				},
			},
		},
		"Fail when querying the server connections returns an error": {
			{
				prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
					mockExpect(t, m, queryServerVersion(), dataVer140004ServerVersionNum)
					mockExpect(t, m, queryIsSuperUser(), dataVer140004IsSuperUserTrue)
					mockExpect(t, m, queryCanExecutePgLsDir(), dataVer140004IsSuperUserTrue)
					mockExpect(t, m, queryPGIsInRecovery(), dataVer140004PGIsInRecoveryTrue)

					mockExpect(t, m, querySettingsMaxConnections(), dataVer140004SettingsMaxConnections)
					mockExpect(t, m, querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld)

					mockExpectErr(m, queryServerCurrentConnectionsUsed())
				},
				check: func(t *testing.T, collr *Collector) {
					assert.Error(t, collectCycle(t, collr))
					assert.Empty(t, committedSeries(collr))
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(
				sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual),
			)
			require.NoError(t, err)

			collr := New()
			collr.db = db
			collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
			defer func() { _ = db.Close() }()

			require.NoError(t, collr.Init(context.Background()))

			for i, step := range test {
				t.Run(fmt.Sprintf("step[%d]", i), func(t *testing.T) {
					step.prepareMock(t, collr, mock)
					step.check(t, collr)
				})
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestCollector_ChartCoverage(t *testing.T) {
	db, mock := newStatementsMock(t)

	collr := New()
	collr.db = db
	collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
	require.NoError(t, collr.Init(context.Background()))
	collr.dbSr = matcher.TRUE()
	now := time.Unix(1_800_000_000, 0)
	collr.now = func() time.Time { return now }

	// pg_stat_statements 1.9 with the PostgreSQL 14 recording; every cycle is a snapshot 10 seconds after the last.
	fx := readStatementFixture(t, "14")
	src := &statementSource{
		statementSourceID: statementSourceID{version: "1.9", serverVersion: 140019},
		function:          `"public"."pg_stat_statements"`,
		info:              `"public"."pg_stat_statements_info"`,
		execTime:          "total_exec_time",
		planning:          true,
		toplevel:          true,
		max:               5000,
		blockSize:         8192,
	}
	sc := manifestScenarios["superuser standby with replication, three cycles"]
	for i, expect := range sc.cycles {
		expect(t, mock)
		expectStatementFixtureRead(t, mock, fx, src, i, i == 0)
		if i == 1 {
			mockExpect(t, mock, queryStatementNames([]uint32{13845}, []uint32{10}),
				[]byte(" kind | oid | name\n---\n database | 13845 | postgres\n user | 10 | postgres\n"))
		}
		require.NoError(t, collectCycle(t, collr))
		now = now.Add(10 * time.Second)
	}
	require.NoError(t, mock.ExpectationsWereMet())

	// The bloat ratio charts exist only for relations the bloat estimate covers, while their size variables come from
	// series every relation has; TestChartManifestV2 checks those charts and their variables.
	collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{
		ExcludeContextPatterns: []string{"postgres.table_bloat_size_perc", "postgres.index_bloat_size_perc"},
		RequiredContexts: map[string][]string{
			"postgres.queries_rate":              {"completed"},
			"postgres.queries_time":              {"execution", "planning"},
			"postgres.queries_latency":           {"execution", "planning"},
			"postgres.queries_rows_rate":         {"rows"},
			"postgres.statements_entries_count":  {"used", "available"},
			"postgres.statements_evictions_rate": {"evictions"},
			"postgres.statement_calls_rate":      {"calls"},
			"postgres.statement_time":            {"execution", "planning"},
			"postgres.statement_latency":         {"execution", "planning"},
			"postgres.statement_rows_rate":       {"rows"},
			"postgres.statement_shared_io_rate":  {"hit", "read"},
			"postgres.statement_temp_io_rate":    {"read", "written"},
		},
	})
}

// The Agent's percentage-of-incremental-row algorithm sends 0 for the first sample it receives; Check's collection is
// never sent, so the first Collect after Check still sends 0 and only the next one a ratio.
func TestCollector_TransactionsRatioFirstSample(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	collr := New()
	collr.db = db
	collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
	require.NoError(t, collr.Init(context.Background()))
	collr.dbSr = matcher.TRUE()

	sc := manifestScenarios["superuser standby with replication, three cycles"]
	sc.cycles[0](t, mock)
	require.NoError(t, collr.Check(context.Background()))

	commit, rollback := `db_xact_commit_perc{database="postgres"}`, `db_xact_rollback_perc{database="postgres"}`
	sc.cycles[1](t, mock)
	expectStatementsNotInstalled(t, mock)
	require.NoError(t, collectCycle(t, collr))
	mx := committedSeries(collr)
	assert.Equal(t, map[string]float64{commit: 0, rollback: 0}, map[string]float64{commit: mx[commit], rollback: mx[rollback]})

	// The second Collect: 100 commits and 3 rollbacks since the first.
	sc.cycles[2](t, mock)
	require.NoError(t, collectCycle(t, collr))
	mx = committedSeries(collr)
	assert.InDelta(t, 100*100.0/103, mx[commit], 1e-9)
	assert.InDelta(t, 100*3.0/103, mx[rollback], 1e-9)
	require.NoError(t, mock.ExpectationsWereMet())
}

// Databases, standby applications and slots that a cycle no longer reports stop their series, so their charts expire
// through the template lifecycle; one that comes back sends again.
func TestCollector_VanishedEntitiesStopTheirSeries(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newRelationsMock(t)
	c.db, c.pgVersion, c.superUser, c.dbSr = db, 140004, new(true), matcher.TRUE()

	// without drops the fixture rows that mention name when vanished is set.
	without := func(data []byte, name string, vanished bool) []byte {
		var kept []string
		for _, line := range strings.Split(string(data), "\n") {
			if !vanished || !strings.Contains(line, name) {
				kept = append(kept, line)
			}
		}
		return []byte(strings.Join(kept, "\n"))
	}
	cycle := func(vanished bool) map[string]float64 {
		c.resetMetrics()
		mockExpect(t, mock, queryReplicationStandbyAppDelta(c.pgVersion), without(dataVer140004ReplStandbyAppDelta, "phys-standby2", vanished))
		mockExpect(t, mock, queryReplicationStandbyAppLag(), without(dataVer140004ReplStandbyAppLag, "phys-standby2", vanished))
		mockExpect(t, mock, queryReplicationSlotFiles(c.pgVersion), without(dataVer140004ReplSlotFiles, "ocean", vanished))
		require.NoError(t, c.doQueryReplicationMetrics())
		mockExpect(t, mock, queryDatabaseStats(), without(dataVer140004DatabaseStats, "production", vanished))
		require.NoError(t, c.doQueryDatabaseStats())
		return publishCycle(t, c)
	}
	series := map[string]string{
		"database":    seriesKey("db_numbackends", "database", "production"),
		"application": seriesKey("repl_standby_app_wal_sent_lag_size", "application", "phys-standby2"),
		"slot":        seriesKey("repl_slot_replslot_files", "slot", "ocean"),
	}
	stays := []string{
		seriesKey("db_numbackends", "database", "postgres"),
		seriesKey("repl_standby_app_wal_sent_lag_size", "application", "walreceiver"),
	}

	for step, vanished := range []bool{false, true, false} {
		mx := cycle(vanished)
		for kind, key := range series {
			if !vanished {
				assert.Contains(t, mx, key, "step %d: %s", step, kind)
			} else {
				assert.NotContains(t, mx, key, "step %d: %s", step, kind)
			}
		}
		for _, key := range stays {
			assert.Contains(t, mx, key, "step %d", step)
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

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
			c.db, c.pgVersion, c.superUser = db, test.pgVersion, new(false)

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
				require.NoError(t, c.doQueryGlobalMetrics())
				mockExpect(t, mock, queryDatabaseStats(), dataVer140004DatabaseStats)
				require.NoError(t, c.doQueryDatabaseStats())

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
			c.db, c.pgVersion = db, pgVersion10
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
			require.ErrorIs(t, c.doQueryXactQueryRunningTime(), interrupted)

			for cycle, samples := range []float64{1, 1, 2} {
				rows := sqlmock.NewRows(columns)
				if cycle != 1 {
					rows.AddRow("idle in transaction", "0.1", "3").
						AddRow("active", "0.5", "0.25").
						AddRow("active", "12", "11")
				}
				mock.ExpectQuery(queryXactQueryRunningTime()).WillReturnRows(rows)
				c.resetMetrics()
				require.NoError(t, c.doQueryXactQueryRunningTime())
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

func TestCollector_doQueryReplicationMetrics_replSlotFilesGate(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }

	tests := map[string]struct {
		superUser           *bool
		canExecutePgLsDir   *bool
		expectSlotFilesCall bool
	}{
		"superuser collects slot files even without pg_ls_dir privilege": {
			superUser:           boolPtr(true),
			canExecutePgLsDir:   boolPtr(false),
			expectSlotFilesCall: true,
		},
		"non-superuser with pg_ls_dir privilege collects slot files": {
			superUser:           boolPtr(false),
			canExecutePgLsDir:   boolPtr(true),
			expectSlotFilesCall: true,
		},
		"non-superuser without pg_ls_dir privilege skips slot files": {
			superUser:           boolPtr(false),
			canExecutePgLsDir:   boolPtr(false),
			expectSlotFilesCall: false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			collr := New()
			collr.db = db
			collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
			require.NoError(t, collr.Init(context.Background()))

			collr.pgVersion = 140004
			collr.superUser = test.superUser
			collr.canExecutePgLsDir = test.canExecutePgLsDir

			mockExpect(t, mock, queryReplicationStandbyAppDelta(collr.pgVersion), dataVer140004ReplStandbyAppDelta)
			mockExpect(t, mock, queryReplicationStandbyAppLag(), dataVer140004ReplStandbyAppLag)
			if test.expectSlotFilesCall {
				mockExpect(t, mock, queryReplicationSlotFiles(collr.pgVersion), dataVer140004ReplSlotFiles)
			}

			assert.NoError(t, collr.doQueryReplicationMetrics())
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func mockExpect(t *testing.T, mock sqlmock.Sqlmock, query string, rows []byte) {
	mock.ExpectQuery(query).WillReturnRows(mustMockRows(t, rows)).RowsWillBeClosed()
}

func mockExpectErr(mock sqlmock.Sqlmock, query string) {
	mock.ExpectQuery(query).WillReturnError(errors.New("mock error"))
}

func mustMockRows(t *testing.T, data []byte) *sqlmock.Rows {
	rows, err := prepareMockRows(data)
	require.NoError(t, err)
	return rows
}

func prepareMockRows(data []byte) (*sqlmock.Rows, error) {
	cols, cells, err := parseMockTable(data)
	if err != nil {
		return nil, err
	}
	rows := sqlmock.NewRows(cols)
	for _, row := range cells {
		values := make([]driver.Value, len(row))
		for i, v := range row {
			values[i] = v
		}
		rows.AddRow(values...)
	}
	return rows, nil
}

// parseMockTable splits psql's aligned output into column names and cell text.
func parseMockTable(data []byte) ([]string, [][]string, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))

	var cols []string
	var rows [][]string

	for sc.Scan() {
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "---") {
			continue
		}

		parts := strings.Split(s, "|")
		for i, v := range parts {
			parts[i] = strings.TrimSpace(v)
		}

		if cols == nil {
			cols = parts
			continue
		}

		if len(parts) != len(cols) {
			return nil, nil, fmt.Errorf("parseMockTable(): columns != values (%d/%d)", len(cols), len(parts))
		}
		rows = append(rows, parts)
	}

	if cols == nil {
		return nil, nil, errors.New("parseMockTable(): no header")
	}

	return cols, rows, nil
}
