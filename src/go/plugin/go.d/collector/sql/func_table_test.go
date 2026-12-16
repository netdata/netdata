// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"io"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
)

func TestSqlInstanceFunctions(t *testing.T) {
	tests := map[string]struct {
		setupCollector func() *Collector
		jobName        string
		wantLen        int
		wantMethodIDs  []string
	}{
		"collector with single function": {
			setupCollector: func() *Collector {
				c := New()
				c.Config.Functions = []ConfigFunction{
					{ID: "test-query", Query: "SELECT 1", Description: "Test query"},
				}
				return c
			},
			jobName:       "postgres_test",
			wantLen:       1,
			wantMethodIDs: []string{"postgres_test:test-query"},
		},
		"collector with multiple functions": {
			setupCollector: func() *Collector {
				c := New()
				c.Config.Functions = []ConfigFunction{
					{ID: "active-queries", Query: "SELECT 1"},
					{ID: "databases", Query: "SELECT 2"},
					{ID: "roles", Query: "SELECT 3"},
				}
				return c
			},
			jobName: "pg_main",
			wantLen: 3,
			wantMethodIDs: []string{
				"pg_main:active-queries",
				"pg_main:databases",
				"pg_main:roles",
			},
		},
		"collector without functions": {
			setupCollector: func() *Collector {
				return New()
			},
			jobName: "empty_job",
			wantLen: 0,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := tc.setupCollector()
			job := jobruntime.NewJobV2(jobruntime.JobV2Config{
				Name:       tc.jobName,
				ModuleName: "sql",
				FullName:   "sql_" + tc.jobName,
				Module:     c,
				Out:        io.Discard,
			})
			methods := sqlInstanceFunctions(job)

			assert.Len(t, methods, tc.wantLen)
			for i, wantID := range tc.wantMethodIDs {
				assert.Equal(t, wantID, methods[i].ID)
				assert.Equal(t, 10, methods[i].UpdateEvery)
			}
		})
	}
}

func TestCollector_CleanupCancelsFunction(t *testing.T) {
	c, mock := newMockCollector(t)
	c.FunctionOnly = true
	c.Functions = []ConfigFunction{{ID: "slow", Query: "SELECT slow"}}
	require.NoError(t, c.Init(t.Context()))
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		Name:       "test",
		ModuleName: "sql",
		FullName:   "sql_test",
		Module:     c,
		Out:        io.Discard,
	})
	handler := sqlMethodHandler(job)
	require.NotNil(t, handler)
	mock.ExpectQuery("SELECT slow").
		WillDelayFor(time.Minute).
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1))
	done := make(chan int, 1)
	go func() { done <- handler.Handle(t.Context(), "test:slow", nil).Status }()
	require.Eventually(t, func() bool { return mock.ExpectationsWereMet() == nil }, time.Second, time.Millisecond)
	c.Cleanup(t.Context())
	assert.Equal(t, 500, <-done)
	assert.Equal(t, 503, handler.Handle(t.Context(), "test:slow", nil).Status)
}
