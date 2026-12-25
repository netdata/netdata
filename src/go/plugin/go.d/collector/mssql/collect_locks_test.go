// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_CurrentLocksUnavailable(t *testing.T) {
	const interval = 10 * time.Second
	counted := func(q *sqlmock.ExpectedQuery) {
		q.WillReturnRows(sqlmock.NewRows([]string{"resource", "count"}).AddRow("OBJECT", 32))
	}

	tests := map[string]struct {
		fail        func(*sqlmock.ExpectedQuery)
		wantTime    time.Duration // of a cycle that tries
		wantSkipped int           // cycles that do not try after a failure
		wantLog     string
	}{
		"error": {
			fail:    func(q *sqlmock.ExpectedQuery) { q.WillReturnError(errors.New("permission denied")) },
			wantLog: "locks by resource query failed: permission denied",
		},
		// Like the driver, when the server is slow to cancel, the mock returns an error that does not name the deadline.
		"slow query": {
			fail:        func(q *sqlmock.ExpectedQuery) { counted(q.WillDelayFor(4 * time.Second)) },
			wantTime:    time.Second,
			wantSkipped: 6,
			wantLog:     "counting the current locks took longer than 1s, next attempt in 1m0s",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				c, m := mockCollector(t)
				c.Logger = logger.NewWithWriter(&log)
				expectHadrEnabled(m, 0)
				engine := collecttest.NewChartEngine(t, c)
				now := int64(0)
				// cycle returns the lock chart as it is sent to the Agent, and the duration of the collection.
				cycle := func(expect func(*sqlmock.ExpectedQuery)) (string, time.Duration) {
					expectRequired(m)
					expectOptional(m)
					expectJobInventory(m).WillReturnRows(jobRows())
					expectReplication(m)
					if expect != nil {
						expect(m.ExpectQuery(queryLocksByResource))
					}
					now += int64(interval / time.Second)
					started := time.Now()
					charts := chartSamples(t, collecttest.CollectPlan(t, c, engine), now)
					took := time.Since(started)
					time.Sleep(interval - took)
					assert.Equal(t, "SET 'requests' = 301\n", charts["lock_stats_requests_OBJECT"])
					assert.Contains(t, charts["user_connections"], "= 15\n")
					return charts["locks_by_resource_OBJECT"], took
				}

				chart, _ := cycle(counted)
				require.Equal(t, "SET 'locks' = 32\n", chart)
				for range 2 {
					chart, took := cycle(test.fail)
					assert.Empty(t, chart)
					assert.Equal(t, test.wantTime, took)
					for range test.wantSkipped {
						chart, took = cycle(nil)
						assert.Empty(t, chart)
						assert.Zero(t, took)
					}
				}
				chart, _ = cycle(counted)
				assert.Equal(t, "SET 'locks' = 32\n", chart)
				assert.Equal(t, 1, strings.Count(log.String(), test.wantLog), log.String())
			})
		})
	}
}
