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
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql/sqlfunc"
)

func TestInstanceFunctions(t *testing.T) {
	c := New()
	assert.Empty(t, instanceFunctions(newTestJob(c)))

	c.Functions = []sqlfunc.Config{{ID: "active-queries", Query: "SELECT 1"}, {ID: "roles", Query: "SELECT 2"}}
	methods := instanceFunctions(newTestJob(c))

	require.Len(t, methods, 2)
	assert.Equal(t, "test:active-queries", methods[0].ID)
	assert.Equal(t, "test:roles", methods[1].ID)
}

func TestCollector_CleanupCancelsFunction(t *testing.T) {
	c, mock := newMockCollector(t)
	c.FunctionOnly = true
	c.Functions = []sqlfunc.Config{{ID: "slow", Query: "SELECT slow"}}
	require.NoError(t, c.Init(t.Context()))
	handler := functionHandler(newTestJob(c))
	require.NotNil(t, handler)
	mock.ExpectQuery("SELECT slow").
		WillDelayFor(time.Minute).
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1))

	done := make(chan int, 1)
	go func() { done <- handler.Handle(t.Context(), "test:slow", nil).Status }()
	require.Eventually(t, func() bool { return mock.ExpectationsWereMet() == nil }, time.Second, time.Millisecond)
	mock.ExpectClose()
	c.Cleanup(t.Context())

	assert.Equal(t, 500, <-done)
	assert.Equal(t, 503, handler.Handle(t.Context(), "test:slow", nil).Status)
}

func newTestJob(c *Collector) *jobruntime.JobV2 {
	return jobruntime.NewJobV2(jobruntime.JobV2Config{
		Name:       "test",
		ModuleName: "sql",
		FullName:   "sql_test",
		Module:     c,
		Out:        io.Discard,
	})
}
