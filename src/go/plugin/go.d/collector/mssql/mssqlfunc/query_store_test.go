// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Azure SQL Database reports ProductVersion 12.x but does expose Query Store.
func TestQueryStoreSupported_AzureSQLDatabaseReportingVersion12(t *testing.T) {
	store := newQueryStore(&testDeps{
		info: ServerInfo{
			MajorVersion:     12,
			AzureSQLDatabase: true,
		},
	})

	supported, err := store.supported(context.Background())
	require.NoError(t, err)
	assert.True(t, supported)
}

// A read of the columns can take long. Another request does not wait for it longer than its own timeout. The clock is
// real, because a fake one stands still while a request waits for a lock.
func TestQueryStore_RespectsContextWhileColumnsAreRead(t *testing.T) {
	tests := map[string]struct {
		connections int
		read        func(context.Context, *queryStore) error
	}{
		"support": {
			connections: 1,
			read: func(ctx context.Context, store *queryStore) error {
				supported, err := store.supported(ctx)
				assert.False(t, supported)
				return err
			},
		},
		"columns": {
			connections: 2,
			read: func(ctx context.Context, store *queryStore) error {
				_, err := store.databaseColumns(ctx, "")
				return err
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)
			db.SetMaxOpenConns(tc.connections)
			for range tc.connections {
				mock.ExpectQuery("SELECT TOP 0").
					WillDelayFor(300 * time.Millisecond).
					WillReturnError(errPermissionDenied)
			}
			store := newQueryStore(&testDeps{
				db: db,
			})
			first := make(chan error, 1)
			go func() {
				_, err := store.databaseColumns(t.Context(), "")
				first <- err
			}()
			// Wait until the first read is inside its query.
			require.Eventually(t, func() bool { return db.Stats().InUse == 1 }, time.Second, time.Millisecond)

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			started := time.Now()
			assert.ErrorIs(t, tc.read(ctx, store), context.DeadlineExceeded)
			assert.Less(t, time.Since(started), 250*time.Millisecond)
			assert.Equal(t, errPermissionDenied, <-first)
		})
	}
}

func TestQueryStoreReader_NamesDatabasesWithoutQueryStore(t *testing.T) {
	var many []string
	for i := range 23 {
		many = append(many, fmt.Sprintf("db%02d", i))
	}
	for name, tc := range map[string]struct {
		off  []string
		want string
	}{
		"none": {},
		"some": {
			off:  []string{"archive", "sales"},
			want: "No data from databases where Query Store is off: archive, sales.",
		},
		"many": {
			off:  many,
			want: "No data from databases where Query Store is off: " + strings.Join(many[:20], ", ") + " and 3 more.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)
			expectQueryStoreDatabases(mock, []string{"shop"}, tc.off)
			expectPlanRuns(mock, "shop")

			response := callPlanHistory(t.Context(), db, FunctionsConfig{})

			require.Equal(t, 200, response.Status, response.Message)
			assert.Equal(t, strings.TrimSpace(planHistoryHelp+"\n\n"+tc.want), response.Help)
			assert.Empty(t, response.Data)
		})
	}
}
