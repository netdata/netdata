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
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_CurrentLocksUnavailable(t *testing.T) {
	const interval = 10 * time.Second
	counted := func(q *sqlmock.ExpectedQuery) {
		q.WillReturnRows(sqlmock.NewRows([]string{"resource", "count"}).AddRow("OBJECT", 32).AddRow("PAGE", 6))
	}

	tests := map[string]struct {
		fail        func(*sqlmock.ExpectedQuery)
		timeout     time.Duration
		wantTime    time.Duration // of a cycle that tries
		wantSkipped int           // cycles that do not try after a failure
		wantLog     string
	}{
		"error": {
			fail:    func(q *sqlmock.ExpectedQuery) { q.WillReturnError(errors.New("permission denied")) },
			wantLog: "locks by resource query failed: permission denied",
		},
		"failure after a count": {
			fail: func(q *sqlmock.ExpectedQuery) {
				q.WillReturnRows(sqlmock.NewRows([]string{"resource", "count"}).
					AddRow("OBJECT", 99).AddRow("KEY", 7).AddRow("PAGE", 3).RowError(2, errors.New("read interrupted")))
			},
			wantLog: "locks by resource query failed: read interrupted",
		},
		"unreadable count": {
			fail: func(q *sqlmock.ExpectedQuery) {
				q.WillReturnRows(sqlmock.NewRows([]string{"resource", "count"}).
					AddRow("OBJECT", 99).AddRow("KEY", nil))
			},
			wantLog: "locks by resource query failed:",
		},
		// Like the driver, when the server is slow to cancel, the mock returns an error that does not name the deadline.
		"slow query": {
			fail:        func(q *sqlmock.ExpectedQuery) { counted(q.WillDelayFor(4 * time.Second)) },
			wantTime:    time.Second,
			wantSkipped: 6,
			wantLog:     "counting the current locks took longer than 1s, next attempt in 1m0s",
		},
		"shorter job timeout": {
			fail:        func(q *sqlmock.ExpectedQuery) { counted(q.WillDelayFor(time.Second)) },
			timeout:     500 * time.Millisecond,
			wantTime:    500 * time.Millisecond,
			wantSkipped: 6,
			wantLog:     "counting the current locks took longer than 500ms, next attempt in 1m0s",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				c, m := mockCollector(t)
				if test.timeout != 0 {
					c.Timeout = confopt.Duration(test.timeout)
				}
				c.Logger = logger.NewWithWriter(&log)
				expectHadrEnabled(m, 0)
				engine := collecttest.NewChartEngine(t, c)
				now := int64(0)
				cycle := func(expect func(*sqlmock.ExpectedQuery), success bool) time.Duration {
					t.Helper()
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
					assert.NotContains(t, charts, "locks_by_resource_KEY")
					if success {
						require.Equal(t, "SET 'locks' = 32\n", charts["locks_by_resource_OBJECT"])
						require.Equal(t, "SET 'locks' = 6\n", charts["locks_by_resource_PAGE"])
					} else {
						assert.Equal(t, "SET 'locks' = \n", charts["locks_by_resource_OBJECT"])
						assert.Equal(t, "SET 'locks' = \n", charts["locks_by_resource_PAGE"])
					}
					return took
				}

				cycle(counted, true)
				for range 2 {
					assert.Equal(t, test.wantTime, cycle(test.fail, false))
					for range test.wantSkipped {
						assert.Zero(t, cycle(nil, false))
					}
				}
				cycle(counted, true)
				assert.Equal(t, 1, strings.Count(log.String(), test.wantLog), log.String())
			})
		})
	}
}

// A resource can disappear on a quiet poll just before a failed read. A silent
// chart would let the Agent interpolate over the failure when the resource returns.
func TestCollector_CurrentLockMembership(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 0)
	engine := collecttest.NewChartEngine(t, c)

	const blank = "SET 'locks' = \n"
	for i, poll := range []struct {
		count  int
		failed bool
		want   string
	}{
		{failed: true}, // no chart before a count
		{count: 30, want: "SET 'locks' = 30\n"},
		{want: blank},
		{failed: true, want: blank},
		{count: 60, want: "SET 'locks' = 60\n"},
		{want: blank},
		{}, // a second successful absence retires the resource
		{failed: true},
		{count: 10, want: "SET 'locks' = 10\n"},
	} {
		expectRequired(m)
		expectOptional(m)
		expectJobInventory(m).WillReturnRows(jobRows())
		expectReplication(m)
		q := m.ExpectQuery(queryLocksByResource)
		if poll.failed {
			q.WillReturnError(errors.New("read interrupted"))
		} else {
			rows := sqlmock.NewRows([]string{"resource", "count"}).AddRow("OBJECT", 2)
			if poll.count > 0 {
				rows.AddRow("KEY", poll.count)
			}
			q.WillReturnRows(rows)
		}
		frames := chartSamples(t, collecttest.CollectPlan(t, c, engine), int64(100+10*i))
		if poll.want == "" {
			assert.NotContains(t, frames, "locks_by_resource_KEY", "poll %d", i)
		} else {
			assert.Equal(t, poll.want, frames["locks_by_resource_KEY"], "poll %d", i)
		}
	}
}
