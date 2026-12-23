// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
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
	counter := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"value"}) }
	errDenied := errors.New("access denied")

	tests := map[string]struct {
		prepare func(sqlmock.Sqlmock)
		wantErr error
	}{
		"ready": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryBatchRequests).WillReturnRows(counter().AddRow(1))
				m.ExpectQuery(querySQLErrors).WillReturnRows(counter().AddRow(1))
				m.ExpectQuery(queryPageSplits).WillReturnRows(counter().AddRow(1))
				m.ExpectExec(queryCheckInstanceViews).WillReturnResult(sqlmock.NewResult(0, 0))
			},
		},
		"performance counters denied": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryBatchRequests).WillReturnError(errDenied)
			},
			wantErr: errDenied,
		},
		"no batch requests counter": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryBatchRequests).WillReturnRows(counter())
			},
			wantErr: sql.ErrNoRows,
		},
		"no SQL errors counter": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryBatchRequests).WillReturnRows(counter().AddRow(1))
				m.ExpectQuery(querySQLErrors).WillReturnRows(counter())
			},
			wantErr: sql.ErrNoRows,
		},
		"no page splits counter": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryBatchRequests).WillReturnRows(counter().AddRow(1))
				m.ExpectQuery(querySQLErrors).WillReturnRows(counter().AddRow(1))
				m.ExpectQuery(queryPageSplits).WillReturnRows(counter())
			},
			wantErr: sql.ErrNoRows,
		},
		"instance view denied": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryBatchRequests).WillReturnRows(counter().AddRow(1))
				m.ExpectQuery(querySQLErrors).WillReturnRows(counter().AddRow(1))
				m.ExpectQuery(queryPageSplits).WillReturnRows(counter().AddRow(1))
				m.ExpectExec(queryCheckInstanceViews).WillReturnError(errDenied)
			},
			wantErr: errDenied,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			m.ExpectQuery(queryServerInfo).
				WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow("16.0", 3))
			test.prepare(m)

			err := c.Check(t.Context())

			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)

			// Collection refreshes the version with session counts, without a separate probe.
			assert.Equal(t, 16, c.currentServerInfo().majorVersion)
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
