// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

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
	require.NotNil(t, c.functionConns.pool)
	assert.Zero(t, c.functionConns.pool.Stats().OpenConnections)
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

	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{Defaults: true})
}

// The DynCfg form submits every schema default, so the defaults must decode to the configuration a job gets without
// them: the constructor's, with the framework defaults for the job-level options the module does not override.
func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema map[string]any `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))
	defaults := schemaDefaults(schema.JSONSchema)
	require.NotEmpty(t, defaults)
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var fromSchema Config
	require.NoError(t, json.Unmarshal(data, &fromSchema))

	want := New().Config
	want.UpdateEvery = collectorapi.UpdateEvery
	want.AutoDetectionRetry = collectorapi.AutoDetectionRetry
	// The form names the provider the constructor leaves empty; both mean no cloud authentication.
	assert.Equal(t, want.CloudAuth.ProviderName(), fromSchema.CloudAuth.ProviderName())
	fromSchema.CloudAuth.Provider = want.CloudAuth.Provider
	assert.Equal(t, want, fromSchema)
}

// schemaDefaults returns the defaults of an object schema's properties, nested objects included. Properties of
// conditional sections are left out: they apply only when the form shows them.
func schemaDefaults(object map[string]any) map[string]any {
	defaults := map[string]any{}
	properties, _ := object["properties"].(map[string]any)
	for name, raw := range properties {
		property, _ := raw.(map[string]any)
		if value, ok := property["default"]; ok {
			defaults[name] = value
		} else if nested := schemaDefaults(property); len(nested) > 0 {
			defaults[name] = nested
		}
	}
	return defaults
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		prepareMock func(*testing.T, *Collector, sqlmock.Sqlmock)
		wantFail    bool
	}{
		"Success when all queries are successful (v14.4)": {
			wantFail: false,
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				collr.dbSelector = matcher.TRUE()

				expectFacts(t, m, standbyFacts)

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

				mockExpect(t, m, queryConnectableDatabases(), dataVer140004QueryableDatabaseList)
				mockExpect(t, m, queryStatUserTables(false), dataVer140004StatUserTablesDBPostgres)
				mockExpect(t, m, queryStatIOUserTables(false), dataVer140004StatIOUserTablesDBPostgres)
				mockExpect(t, m, queryStatUserIndexes(false), dataVer140004StatUserIndexesDBPostgres)
				mockExpect(t, m, queryBloat(false), dataVer140004Bloat)
				mockExpect(t, m, queryColumnNullStats(false), dataVer140004ColumnsStats)
			},
		},
		"Fail when the connection is lost during collection (v14.4)": {
			wantFail: true,
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				expectFacts(t, m, standbyFacts)

				mockExpect(t, m, querySettingsMaxConnections(), dataVer140004SettingsMaxConnections)
				mockExpect(t, m, querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld)

				mockExpect(t, m, queryServerCurrentConnectionsUsed(), dataVer140004ServerCurrentConnections)
				m.ExpectQuery(queryServerConnectionsState()).WillReturnError(pgError("FATAL", "57P01"))
			},
		},
		"Success when a collection query fails on its own": {
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				expectQueries(t, m, primaryCycleQueries(true), map[string]error{
					queryWALWrites(140004): pgError("ERROR", "55000"),
				}, nil)
			},
		},
		"Fail when the first read of the server facts returns an error": {
			wantFail: true,
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				mockExpectErr(m, queryServerFacts())
			},
		},
		"Fail when the connection is lost reading the max connections setting": {
			wantFail: true,
			prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
				expectFacts(t, m, standbyFacts)

				m.ExpectQuery(querySettingsMaxConnections()).WillReturnError(io.ErrUnexpectedEOF)
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock := newMock(t)

			collr := New()
			collr.db = db
			collr.MaxDBTables, collr.MaxDBIndexes = 0, 0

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
					collr.dbSelector = matcher.TRUE()
					expectFacts(t, m, standbyFacts)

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

					mockExpect(t, m, queryConnectableDatabases(), dataVer140004QueryableDatabaseList)
					mockExpect(t, m, queryStatUserTables(false), dataVer140004StatUserTablesDBPostgres)
					mockExpect(t, m, queryStatIOUserTables(false), dataVer140004StatIOUserTablesDBPostgres)
					mockExpect(t, m, queryStatUserIndexes(false), dataVer140004StatUserIndexesDBPostgres)
					mockExpect(t, m, queryBloat(false), dataVer140004Bloat)
					mockExpect(t, m, queryColumnNullStats(false), dataVer140004ColumnsStats)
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
		"Fail when the first read of the server facts returns an error": {
			{
				prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
					mockExpectErr(m, queryServerFacts())
				},
				check: func(t *testing.T, collr *Collector) {
					assert.Error(t, collectCycle(t, collr))
					assert.Empty(t, committedSeries(collr))
				},
			},
		},
		"Fail when the connection is lost reading the max connections setting": {
			{
				prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
					expectFacts(t, m, standbyFacts)

					m.ExpectQuery(querySettingsMaxConnections()).WillReturnError(pgError("FATAL", "57P01"))
				},
				check: func(t *testing.T, collr *Collector) {
					assert.Error(t, collectCycle(t, collr))
					assert.Empty(t, committedSeries(collr))
				},
			},
		},
		"Fail when the connection is lost querying the server connections": {
			{
				prepareMock: func(t *testing.T, collr *Collector, m sqlmock.Sqlmock) {
					expectFacts(t, m, standbyFacts)

					mockExpect(t, m, querySettingsMaxConnections(), dataVer140004SettingsMaxConnections)
					mockExpect(t, m, querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld)

					m.ExpectQuery(queryServerCurrentConnectionsUsed()).
						WillReturnError(&net.OpError{
							Op:  "read",
							Net: "tcp",
							Err: syscall.ECONNRESET,
						})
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
			db, mock := newMock(t)

			collr := New()
			collr.db = db
			collr.MaxDBTables, collr.MaxDBIndexes = 0, 0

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
	collr.dbSelector = matcher.TRUE()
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
	for i, expect := range superuserStandbyCycles {
		expect(t, mock)
		expectStatementFixtureRead(t, mock, fx, src, i, i == 0)
		if i == 1 {
			expectOwnStatements(t, mock, src)
			mockExpect(t, mock, queryStatementNames([]uint32{13845}, []uint32{10}),
				[]byte(" kind | oid | name\n---\n database | 13845 | postgres\n user | 10 | postgres\n"))
		}
		require.NoError(t, collectCycle(t, collr))
		now = now.Add(10 * time.Second)
	}
	require.NoError(t, mock.ExpectationsWereMet())

	// The bloat ratio charts exist only for relations the bloat estimate covers, while their size variables come from
	// series every relation has; TestBloatAlertSizeVariables checks those charts and their variables.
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
	db, mock := newMock(t)

	collr := New()
	collr.db = db
	collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
	require.NoError(t, collr.Init(context.Background()))
	collr.dbSelector = matcher.TRUE()

	superuserStandbyCycles[0](t, mock)
	require.NoError(t, collr.Check(context.Background()))

	commit, rollback := `db_xact_commit_perc{database="postgres"}`, `db_xact_rollback_perc{database="postgres"}`
	superuserStandbyCycles[1](t, mock)
	expectStatementsNotInstalled(t, mock)
	require.NoError(t, collectCycle(t, collr))
	mx := committedSeries(collr)
	assert.Equal(t, map[string]float64{commit: 0, rollback: 0}, map[string]float64{commit: mx[commit], rollback: mx[rollback]})

	// The second Collect: 100 commits and 3 rollbacks since the first.
	superuserStandbyCycles[2](t, mock)
	require.NoError(t, collectCycle(t, collr))
	mx = committedSeries(collr)
	assert.InDelta(t, 100*100.0/103, mx[commit], 1e-9)
	assert.InDelta(t, 100*3.0/103, mx[rollback], 1e-9)
	require.NoError(t, mock.ExpectationsWereMet())
}

// In the cycles after the first: readings refreshed less often than every cycle (settings, bloat estimates, null
// columns) carry over, so no series of the first cycle goes missing; a ratio of two counters is their increase since
// the previous cycle, as a whole percentage; and a reading a relation starts reporting appears then. Each cycle after
// the first adds counterBumps once more.
func TestCollector_LaterCycles(t *testing.T) {
	db, mock := newMock(t)

	collr := New()
	collr.db = db
	collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
	require.NoError(t, collr.Init(context.Background()))
	collr.dbSelector = matcher.TRUE()

	perc := func(part, total int64) float64 { return float64(part * 100 / total) }
	database := func(metric string) string { return seriesKey(metric, "database", "postgres") }
	// The I/O bumps apply to this table (relid 1003); the statistics bumps apply to every table of the database.
	table := func(metric string) string { return tableSeries(metric, "postgres", "public", "pgbench_tellers") }
	stats := counterBumps["database_stats"]["postgres"]
	tableStats := counterBumps["stat_user_tables"]["postgres"]
	io := counterBumps["statio_user_tables"]["1003"]
	ioRatio := func(pair string) float64 {
		read := io[pair+"_blks_read_bytes"]
		return perc(read, read+io[pair+"_blks_hit_bytes"])
	}
	// TOAST and TOAST index I/O and the autovacuum and autoanalyze ages are first reported in the second cycle.
	firstReported := []string{
		table("table_toast_blks_read"),
		table("table_toast_blks_hit"),
		table("table_tidx_blks_read"),
		table("table_tidx_blks_hit"),
		table("table_last_autovacuum_ago"),
		table("table_last_autoanalyze_ago"),
	}
	lateRatios := []string{table("table_toast_blks_read_perc"), table("table_tidx_blks_read_perc")}

	var first map[string]float64
	for i, expect := range superuserStandbyCycles {
		expect(t, mock)
		if i == 0 {
			expectStatementsNotInstalled(t, mock)
		}
		require.NoError(t, collectCycle(t, collr))
		mx := committedSeries(collr)

		if i == 0 {
			first = mx
			for _, key := range append(firstReported, lateRatios...) {
				assert.NotContains(t, mx, key, "cycle 1")
			}
			continue
		}
		var missing []string
		for key := range first {
			if _, ok := mx[key]; !ok {
				missing = append(missing, key)
			}
		}
		assert.Empty(t, missing, "cycle %d: series of the first cycle", i+1)

		bumps := int64(i)
		want := map[string]float64{
			database("db_blks_read_perc"): perc(stats["blks_read_bytes"],
				stats["blks_read_bytes"]+stats["blks_hit_bytes"]),
			database("db_tup_fetched_perc"):     perc(stats["tup_fetched"], stats["tup_returned"]),
			table("table_n_tup_hot_upd_perc"):   perc(tableStats["n_tup_hot_upd"], tableStats["n_tup_upd"]),
			table("table_heap_blks_read_perc"):  ioRatio("heap"),
			table("table_idx_blks_read_perc"):   ioRatio("idx"),
			table("table_toast_blks_read"):      float64(bumps * io["toast_blks_read_bytes"]),
			table("table_toast_blks_hit"):       float64(bumps * io["toast_blks_hit_bytes"]),
			table("table_tidx_blks_read"):       float64(bumps * io["tidx_blks_read_bytes"]),
			table("table_tidx_blks_hit"):        float64(bumps * io["tidx_blks_hit_bytes"]),
			table("table_last_autovacuum_ago"):  float64(bumps * tableStats["last_autovacuum"]),
			table("table_last_autoanalyze_ago"): float64(bumps * tableStats["last_autoanalyze"]),
			table("table_toast_blks_read_perc"): ioRatio("toast"),
			table("table_tidx_blks_read_perc"):  ioRatio("tidx"),
		}
		if i == 1 {
			// A pair's first observation is only its baseline.
			for _, key := range lateRatios {
				assert.NotContains(t, mx, key, "cycle 2")
				delete(want, key)
			}
		}
		got := make(map[string]float64, len(want))
		for key := range want {
			if v, ok := mx[key]; ok {
				got[key] = v
			}
		}
		assert.Equal(t, want, got, "cycle %d", i+1)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

// Databases, standby applications and slots that a cycle no longer reports stop their series, so their charts expire
// through the template lifecycle; one that comes back sends again.
func TestCollector_VanishedEntitiesStopTheirSeries(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db, c.server.version, c.server.superUser, c.dbSelector = db, 140004, true, matcher.TRUE()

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
		mockExpect(
			t,
			mock,
			queryReplicationStandbyAppDelta(c.server.version),
			without(dataVer140004ReplStandbyAppDelta, "phys-standby2", vanished),
		)
		mockExpect(
			t,
			mock,
			queryReplicationStandbyAppLag(),
			without(dataVer140004ReplStandbyAppLag, "phys-standby2", vanished),
		)
		mockExpect(
			t,
			mock,
			queryReplicationSlotFiles(c.server.version),
			without(dataVer140004ReplSlotFiles, "ocean", vanished),
		)
		require.NoError(t, c.collectReplication(c.now()))
		mockExpect(t, mock, queryDatabaseStats(), without(dataVer140004DatabaseStats, "production", vanished))
		runCollectionQuery(t, c, opDatabaseStats, c.collectDatabaseStats)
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

func TestCreator(t *testing.T) {
	assert.Panics(t, func() { Creator(nil) })

	h := newTestPlanHistory(t)
	creator := Creator(h)

	collr, ok := creator.CreateV2().(*Collector)
	require.True(t, ok)
	assert.Same(t, h, collr.planHistory)

	agentFunctions := creator.AgentFunctions()
	require.Len(t, agentFunctions, 1)
	fn := agentFunctions[0]
	assert.Equal(t, pgfunc.PlanHistoryMethodID, fn.ID)
	assert.Equal(t, "postgres:plan-history", fn.FunctionName)
	assert.Equal(t, "logs", fn.ResponseType)
	assert.True(t, fn.RawRequest)
	assert.True(t, fn.RequireCloud)
	require.NotNil(t, fn.Available)
	assert.False(t, fn.Available())
	require.NoError(t, h.Write(t.Context(), "primary", pgfunc.PlanEvent{Message: "First plan recorded"}))
	assert.True(t, fn.Available())

	var shared []string
	for _, cfg := range creator.SharedFunctions() {
		shared = append(shared, cfg.ID)
	}
	assert.NotContains(t, shared, pgfunc.PlanHistoryMethodID)

	// Agent Functions run without a job: the handler reads the stream.
	assert.IsType(t, &eventjournal.LogsHandler{}, creator.MethodHandler(nil))
	var _ collectorapi.Creator = creator
}
