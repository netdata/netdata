// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"testing"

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
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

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

			assert.NoError(t, collr.collectReplication())
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
