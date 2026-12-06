// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_collectReplication_replSlotFilesGate(t *testing.T) {
	tests := map[string]struct {
		version             int
		superUser           bool
		canExecutePgLsDir   bool
		expectSlotFilesCall bool
	}{
		"superuser collects slot files even without pg_ls_dir privilege": {
			version:             140004,
			superUser:           true,
			canExecutePgLsDir:   false,
			expectSlotFilesCall: true,
		},
		"non-superuser with pg_ls_dir privilege collects slot files": {
			version:             140004,
			superUser:           false,
			canExecutePgLsDir:   true,
			expectSlotFilesCall: true,
		},
		"non-superuser without pg_ls_dir privilege skips slot files": {
			version:             140004,
			superUser:           false,
			canExecutePgLsDir:   false,
			expectSlotFilesCall: false,
		},
		"PostgreSQL 11 non-superuser with pg_ls_dir privilege collects slot files": {
			version:             110022,
			superUser:           false,
			canExecutePgLsDir:   true,
			expectSlotFilesCall: true,
		},
		// PostgreSQL 10 grants EXECUTE on pg_ls_dir() to PUBLIC but refuses non-superusers inside the function.
		"PostgreSQL 10 non-superuser with pg_ls_dir privilege skips slot files": {
			version:             100023,
			superUser:           false,
			canExecutePgLsDir:   true,
			expectSlotFilesCall: false,
		},
		"PostgreSQL 10 superuser collects slot files": {
			version:             100023,
			superUser:           true,
			canExecutePgLsDir:   true,
			expectSlotFilesCall: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock := newMock(t)

			collr := New()
			collr.db = db
			collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
			require.NoError(t, collr.Init(context.Background()))

			collr.server.version = test.version
			collr.server.superUser = test.superUser
			collr.server.canExecutePgLsDir = test.canExecutePgLsDir

			mockExpect(t, mock, queryReplicationStandbyAppDelta(collr.server.version), dataVer140004ReplStandbyAppDelta)
			mockExpect(t, mock, queryReplicationStandbyAppLag(), dataVer140004ReplStandbyAppLag)
			if test.expectSlotFilesCall {
				mockExpect(t, mock, queryReplicationSlotFiles(collr.server.version), dataVer140004ReplSlotFiles)
			}

			assert.NoError(t, collr.collectReplication(collr.now()))
			assert.NoError(t, mock.ExpectationsWereMet())
			// sqlmock rejects a query after the last expectation without calling the query matcher; the collector
			// would record that rejection as a failed query.
			assert.Empty(t, collr.queries.backoff, "unplanned query")
		})
	}
}

// A standby application that only a failed read listed is dropped when the successful listing omits it.
func TestCollector_PartialStandbyListingDoesNotKeepApplications(t *testing.T) {
	c := New()
	c.UpdateEvery = 1
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db, c.server.version = db, 140004
	now := time.Unix(1_800_000_000, 0)
	deltaColumns := []string{"application_name", "sent_delta", "write_delta", "flush_delta", "replay_delta"}
	lagColumns := []string{"application_name", "write_lag", "flush_lag", "replay_lag"}

	for i, cycle := range []struct {
		delta, lag *sqlmock.Rows
		want       []string
	}{
		{
			delta: sqlmock.NewRows(deltaColumns).
				AddRow("standby-a", "1", "1", "1", "1").
				AddRow("standby-b", "1", "1", "1", "1"),
			lag:  sqlmock.NewRows(lagColumns).AddRow("standby-a", "1", "1", "1").AddRow("standby-b", "1", "1", "1"),
			want: []string{"standby-a", "standby-b"},
		},
		{
			// standby-b disconnects: the delta read returns its row and then fails, the lag listing omits it.
			delta: sqlmock.NewRows(deltaColumns).
				AddRow("standby-b", "1", "1", "1", "1").
				AddRow("standby-a", "1", "1", "1", "1").
				RowError(1, pgError("ERROR", "57014")),
			lag:  sqlmock.NewRows(lagColumns).AddRow("standby-a", "1", "1", "1"),
			want: []string{"standby-a"},
		},
	} {
		c.resetMetrics()
		mock.ExpectQuery(queryReplicationStandbyAppDelta(c.server.version)).
			WillReturnRows(cycle.delta).
			RowsWillBeClosed()
		mock.ExpectQuery(queryReplicationStandbyAppLag()).WillReturnRows(cycle.lag).RowsWillBeClosed()
		cycleStart := now.Add(time.Duration(i) * time.Second)
		require.NoError(t, c.runQuery(cycleStart, opStandbyWALDelta, c.collectStandbyAppWALDelta))
		require.NoError(t, c.runQuery(cycleStart, opStandbyWALLag, c.collectStandbyAppWALLag))
		c.deriveMetrics()
		assert.ElementsMatch(t, cycle.want, slices.Collect(maps.Keys(c.mx.replApps)), "cycle %d", i+1)
	}
	assert.NoError(t, mock.ExpectationsWereMet())
}
