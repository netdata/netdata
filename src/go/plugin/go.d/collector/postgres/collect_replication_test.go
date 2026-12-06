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
			db, mock := newMock(t)

			collr := New()
			collr.db = db
			collr.MaxDBTables, collr.MaxDBIndexes = 0, 0
			require.NoError(t, collr.Init(context.Background()))

			collr.server.version = 140004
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
