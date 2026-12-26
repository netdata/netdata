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

func TestQueryStoreSupported_RespectsContextWhileAnotherProbeRuns(t *testing.T) {
	db, mock := newMockDB(t)
	db.SetMaxOpenConns(1)
	mock.MatchExpectationsInOrder(false)

	mock.ExpectQuery("SELECT TOP 0").
		WillDelayFor(300 * time.Millisecond).
		WillReturnError(errPermissionDenied)

	store := newQueryStore(&testDeps{
		db: db,
	})

	discoveryDone := make(chan error, 1)
	go func() {
		_, err := store.databaseColumns(context.Background(), "")
		discoveryDone <- err
	}()

	// Wait until column discovery is inside the delayed database query.
	require.Eventually(t, func() bool { return db.Stats().InUse == 1 }, time.Second, time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	supported, err := store.supported(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, supported)
	assert.Less(t, time.Since(started), 250*time.Millisecond)
	assert.Equal(t, errPermissionDenied, <-discoveryDone)
}

func TestQueryStoreColumns_RespectsContextWhileAnotherProbeRuns(t *testing.T) {
	db, mock := newMockDB(t)
	db.SetMaxOpenConns(2)
	mock.MatchExpectationsInOrder(false)

	mock.ExpectQuery("SELECT TOP 0").
		WillDelayFor(300 * time.Millisecond).
		WillReturnError(errPermissionDenied)
	mock.ExpectQuery("SELECT TOP 0").
		WillDelayFor(300 * time.Millisecond).
		WillReturnError(errPermissionDenied)

	store := newQueryStore(&testDeps{
		db: db,
	})

	firstDone := make(chan error, 1)
	go func() {
		_, err := store.databaseColumns(context.Background(), "")
		firstDone <- err
	}()

	require.Eventually(t, func() bool { return db.Stats().InUse == 1 }, time.Second, time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := store.databaseColumns(ctx, "")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 250*time.Millisecond)
	assert.Equal(t, errPermissionDenied, <-firstDone)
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
