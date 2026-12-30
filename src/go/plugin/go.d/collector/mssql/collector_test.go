// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, &Collector{}, configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		change  func(*Config)
		wantErr string
	}{
		"defaults": {
			change: func(*Config) {},
		},
		"empty DSN": {
			change:  func(cfg *Config) { cfg.DSN = "" },
			wantErr: "dsn not set",
		},
		"session history limits": {
			change: func(cfg *Config) {
				cfg.Functions.SessionHistory.Retention.MaxSize = "256MB"
				cfg.Functions.SessionHistory.Retention.MaxDuration = "1d"
			},
		},
		"empty session history limits": {
			change: func(cfg *Config) { cfg.Functions.SessionHistory.Retention = mssqlfunc.SessionHistoryRetentionConfig{} },
		},
		"session history without room": {
			change:  func(cfg *Config) { cfg.Functions.SessionHistory.Retention.MaxSize = "255MB" },
			wantErr: "functions.session_history.retention.max_size must be at least 256MB",
		},
		"session history kept forever": {
			change:  func(cfg *Config) { cfg.Functions.SessionHistory.Retention.MaxDuration = "0" },
			wantErr: "functions.session_history.retention.max_duration must be at least 1d",
		},
		"session history size that is not a size": {
			change:  func(cfg *Config) { cfg.Functions.SessionHistory.Retention.MaxSize = "big" },
			wantErr: "functions.session_history.retention.max_size",
		},
		"incomplete Azure AD service principal": {
			change: func(cfg *Config) {
				cfg.CloudAuth.Provider = cloudauth.ProviderAzureAD
				cfg.CloudAuth.AzureAD = &cloudauth.AzureADAuthConfig{
					Mode: cloudauth.AzureADAuthModeServicePrincipal,
					ModeServicePrincipal: &cloudauth.AzureADModeServicePrincipalConfig{
						ClientID: "client-id",
						TenantID: "tenant-id",
					},
				}
			},
			wantErr: "client_secret",
		},
		"Azure AD with a non-URL DSN": {
			change: func(cfg *Config) {
				cfg.DSN = "server=localhost;database=master"
				useDefaultAzureAD(cfg)
			},
			wantErr: "add cloud_auth to the DSN",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			defer c.Cleanup(t.Context())
			test.change(&c.Config)

			err := c.Init(t.Context())

			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func useDefaultAzureAD(cfg *Config) {
	cfg.CloudAuth.Provider = cloudauth.ProviderAzureAD
	cfg.CloudAuth.AzureAD = &cloudauth.AzureADAuthConfig{
		Mode: cloudauth.AzureADAuthModeDefault,
	}
}

func TestCollector_Check(t *testing.T) {
	errDenied := errors.New("access denied")
	counters := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"object", "counter", "instance", "value"}) }

	tests := map[string]struct {
		prepare func(sqlmock.Sqlmock)
		wantErr string
	}{
		"ready": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryPerformanceCounters).WillReturnRows(requiredCounterRows())
				m.ExpectExec(queryCheckInstanceViews).WillReturnResult(sqlmock.NewResult(0, 0))
			},
		},
		"performance counters denied": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryPerformanceCounters).WillReturnError(errDenied)
			},
			wantErr: "performance counters query failed: access denied",
		},
		"no batch requests counter": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryPerformanceCounters).WillReturnRows(counters().
					AddRow("SQLServer:SQL Errors", "Errors/sec", "User Errors", 1).
					AddRow("SQLServer:Access Methods", "Page Splits/sec", "", 1))
			},
			wantErr: "performance counter 'SQL Statistics:Batch Requests/sec' not found",
		},
		"no user errors counter": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryPerformanceCounters).WillReturnRows(counters().
					AddRow("SQLServer:SQL Statistics", "Batch Requests/sec", "", 1).
					AddRow("SQLServer:SQL Errors", "Errors/sec", "Info Errors", 1).
					AddRow("SQLServer:Access Methods", "Page Splits/sec", "", 1))
			},
			wantErr: "performance counter 'SQL Errors:Errors/sec' not found",
		},
		"page splits only in another object": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryPerformanceCounters).WillReturnRows(counters().
					AddRow("SQLServer:SQL Statistics", "Batch Requests/sec", "", 1).
					AddRow("SQLServer:SQL Errors", "Errors/sec", "User Errors", 1).
					AddRow("SQLServer:Other Access Methods", "Page Splits/sec", "", 1))
			},
			wantErr: "performance counter 'Access Methods:Page Splits/sec' not found",
		},
		"instance view denied": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryPerformanceCounters).WillReturnRows(requiredCounterRows())
				m.ExpectExec(queryCheckInstanceViews).WillReturnError(errDenied)
			},
			wantErr: "instance views check failed: access denied",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			m.ExpectQuery(queryServerInfo).
				WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow("16.0", 3))
			test.prepare(m)

			err := c.Check(t.Context())

			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)

			// Collection refreshes the version with session counts, without a separate probe.
			assert.Equal(t, 16, c.currentServerInfo().MajorVersion)
			expectHadrEnabled(m, 1)
			expectAllMetrics(m)
			require.NoError(t, collectCycle(t, c, t.Context()))
		})
	}
}

func TestCollector_CanceledContext(t *testing.T) {
	c := New()
	c.DSN = "sqlserver://127.0.0.1:0"
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	require.ErrorIs(t, collectCycle(t, c, ctx), context.Canceled)
}
