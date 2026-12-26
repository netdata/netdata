// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The server is two hours ahead of UTC.
var (
	backupNowUTC   = time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)
	backupNowLocal = backupNowUTC.Add(2 * time.Hour)
)

var appCreated = backupNowLocal.Add(-240 * time.Hour)

func appHistory(lastID int64, full any) *sqlmock.Rows {
	return backupRows().AddRow(5, "app", "A", appCreated, true, backupNowLocal, backupNowUTC, lastID, full, nil, nil)
}

func expectBackups(m sqlmock.Sqlmock, after int64, rows *sqlmock.Rows) {
	expectBackupAccess(m, 1)
	m.ExpectQuery(queryBackups).WithArgs(sql.Named("after", after)).WillReturnRows(rows)
}

// expectBackupRescan covers the read of all history that follows an incomplete one in the same poll.
func expectBackupRescan(m sqlmock.Sqlmock, rows *sqlmock.Rows) {
	m.ExpectQuery(queryBackups).WithArgs(sql.Named("after", int64(0))).WillReturnRows(rows)
}

// timesWithoutBackup collects once and returns the values by database and type.
func timesWithoutBackup(t *testing.T, c *Collector) map[string]time.Duration {
	t.Helper()
	require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
		c.collectBackups(ctx)
		return nil
	}))

	got := make(map[string]time.Duration)
	c.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
			if math.IsNaN(value) {
				return // Only measured ages have a duration.
			}
			database, _ := labels.Get("database")
			kind := strings.TrimPrefix(metric, "database_time_without_backup_")
			got[database+" "+kind] = time.Duration(value) * time.Second
		})
	return got
}

func TestCollector_TimeWithoutBackup(t *testing.T) {
	const day = 24 * time.Hour
	for name, test := range map[string]struct {
		hasLogBackups           bool
		full, differential, log any
		want                    map[string]time.Duration
	}{
		"never backed up": {
			hasLogBackups: true,
			want:          map[string]time.Duration{"app full": 10 * day, "app log": 10 * day},
		},
		"all types": {
			hasLogBackups: true, full: backupNowUTC.Add(-3 * day),
			differential: backupNowUTC.Add(-7 * time.Hour), log: backupNowUTC.Add(-15 * time.Minute),
			want: map[string]time.Duration{"app full": 3 * day, "app differential": 7 * time.Hour, "app log": 15 * time.Minute},
		},
		"simple recovery": {
			full: backupNowUTC.Add(-3 * day), log: backupNowUTC.Add(-5 * day),
			want: map[string]time.Duration{"app full": 3 * day},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectBackups(m, 0, backupRows().AddRow(5, "app", "A", appCreated, test.hasLogBackups,
				backupNowLocal, backupNowUTC, 900, test.full, test.differential, test.log))
			assert.Equal(t, test.want, timesWithoutBackup(t, c))
		})
	}
}

func TestCollector_BackupDuringRepeatedHour(t *testing.T) {
	// Created at 01:50 before fall back, backed up at 01:10 after. Only the UTC
	// finish time can measure the age. Local creation time is for the fallback.
	local := func(hour, minute int) time.Time { return time.Date(2026, 11, 1, hour, minute, 0, 0, time.UTC) }
	c, m := mockCollector(t)
	expectBackups(m, 0, backupRows().AddRow(5, "app", "A", local(1, 50), false,
		local(1, 20), local(6, 20), 900, local(6, 10), nil, nil))
	assert.Equal(t, map[string]time.Duration{"app full": 10 * time.Minute}, timesWithoutBackup(t, c))
}

func TestCollector_BackupHistoryIsReadInParts(t *testing.T) {
	c, m := mockCollector(t)
	poll := func(after, lastID int64, full any) time.Duration {
		t.Helper()
		expectBackups(m, after, appHistory(lastID, full))
		return timesWithoutBackup(t, c)["app full"]
	}
	assert.Equal(t, 30*time.Hour, poll(0, 900, backupNowUTC.Add(-30*time.Hour)))
	assert.Equal(t, 30*time.Hour, poll(800, 900, nil))
	assert.Equal(t, time.Hour, poll(800, 902, backupNowUTC.Add(-time.Hour)))
	assert.Equal(t, time.Hour, poll(802, 902, backupNowUTC.Add(-2*time.Hour)))
	expectBackups(m, 802, appHistory(40, nil))
	expectBackupRescan(m, appHistory(40, backupNowUTC.Add(-50*time.Hour)))
	assert.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"], "purged backups still count")
	c.forgetOtherServer(serverStart.Add(time.Hour))
	assert.Equal(t, 70*time.Hour, poll(0, 5000, backupNowUTC.Add(-70*time.Hour)), "server changed")
}

func TestCollector_BackupCatalogVisibility(t *testing.T) {
	c, m := mockCollector(t)
	other := func(lastID int64) *sqlmock.Rows {
		return backupRows().
			AddRow(6, "other", "B", appCreated, false, backupNowLocal, backupNowUTC, lastID, nil, nil, nil).
			AddRow(7, "model_msdb", "C", appCreated, false, backupNowLocal, backupNowUTC, lastID, nil, nil, nil)
	}
	expectBackups(m, 0, other(900))
	assert.Equal(t, map[string]time.Duration{"other full": 240 * time.Hour}, timesWithoutBackup(t, c))

	// Another database becomes visible, with a backup outside the overlap.
	expectBackups(
		m,
		800,
		other(1000).AddRow(5, "app", "A", appCreated, false, backupNowLocal, backupNowUTC, 1000, nil, nil, nil),
	)
	expectBackupRescan(m, other(1000).AddRow(5, "app", "A", appCreated, false, backupNowLocal, backupNowUTC, 1000,
		backupNowUTC.Add(-2*time.Hour), backupNowUTC.Add(-time.Hour), nil))
	assert.Equal(t, map[string]time.Duration{
		"other full": 240 * time.Hour, "app full": 2 * time.Hour, "app differential": time.Hour,
	}, timesWithoutBackup(t, c))

	// A lock or AUTO_CLOSE now hides app through more than 100 backups.
	expectBackups(m, 900, other(1500))
	assert.Equal(t, map[string]time.Duration{"other full": 240 * time.Hour}, timesWithoutBackup(t, c))
	expectBackups(m, 1400, appHistory(1500, nil))
	expectBackupRescan(m, backupRows().AddRow(5, "app", "A", appCreated, true, backupNowLocal, backupNowUTC, 1500,
		nil, nil, backupNowUTC.Add(-time.Minute)))
	assert.Equal(t, map[string]time.Duration{
		"app full": 2 * time.Hour, "app differential": time.Hour, "app log": time.Minute,
	}, timesWithoutBackup(t, c))
}

func TestCollector_BackupRescanIsAtomic(t *testing.T) {
	c, m := mockCollector(t)
	old := backupNowUTC.Add(-24 * time.Hour)
	expectBackups(m, 0, appHistory(900, old))
	require.Equal(t, 24*time.Hour, timesWithoutBackup(t, c)["app full"])

	// A later row requires a full read after the first row offered a newer backup.
	// Neither that value nor the new cursor may survive a failed full read.
	rescan := func() {
		expectBackups(m, 800, appHistory(1200, backupNowUTC).
			AddRow(6, "other", "B", appCreated, false, backupNowLocal, backupNowUTC, 1200, nil, nil, nil))
	}
	rescan()
	expectBackupRescan(m, appHistory(1200, backupNowUTC.Add(-time.Hour)).
		AddRow(6, "other", "B", appCreated, false, backupNowLocal, backupNowUTC, 1200, "bad time", nil, nil))
	assert.Empty(t, timesWithoutBackup(t, c))

	rescan()
	expectBackupRescan(m, appHistory(1201, nil).
		AddRow(6, "other", "B", appCreated, false, backupNowLocal, backupNowUTC, 1201, old, nil, nil))
	assert.Equal(t, map[string]time.Duration{
		"app full": 24 * time.Hour, "app log": 240 * time.Hour, "other full": 24 * time.Hour,
	}, timesWithoutBackup(t, c))

	// A completely hidden catalog gives no new checkpoint.
	expectBackups(m, 1101, backupRows())
	assert.Empty(t, timesWithoutBackup(t, c))
	expectBackups(m, 1101, appHistory(1202, nil))
	assert.Equal(t, 24*time.Hour, timesWithoutBackup(t, c)["app full"])
}

func TestCollector_BackupIdentity(t *testing.T) {
	for name, tc := range map[string]struct {
		name, guid string
		created    time.Time
	}{
		"replacement within the same second": {name: "app", guid: "B", created: appCreated},
		"rename within the same second":      {name: "new", guid: "A", created: appCreated},
		"renamed back to the same name":      {name: "app", guid: "A", created: appCreated.Add(time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectBackups(m, 0, appHistory(900, backupNowUTC.Add(-time.Hour)))
			require.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"])
			rows := func() *sqlmock.Rows {
				return backupRows().
					AddRow(5, tc.name, tc.guid, tc.created, false, backupNowLocal, backupNowUTC, 1000, nil, nil, nil)
			}
			expectBackups(m, 800, rows())
			expectBackupRescan(m, rows())
			assert.Equal(
				t,
				map[string]time.Duration{tc.name + " full": backupNowLocal.Sub(tc.created)},
				timesWithoutBackup(t, c),
			)
		})
	}
}

func TestCollector_BackupHistoryTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		warm, rescan bool
		after        int64
	}{
		"first read":         {},
		"history shrank":     {warm: true, rescan: true},
		"old nonzero cursor": {warm: true, after: 402},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				c, m := mockCollector(t)
				c.Logger = logger.NewWithWriter(&log)
				if tc.warm {
					expectBackups(m, 0, appHistory(502, backupNowUTC.Add(-time.Hour)))
					require.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"])
				}
				// Like the driver, when the server is slow to cancel, the mock returns an error that does not name the deadline.
				slow := func() {
					t.Helper()
					if tc.rescan {
						expectBackups(m, 402, appHistory(500, nil))
					} else {
						expectBackupAccess(m, 1)
					}
					m.ExpectQuery(queryBackups).WithArgs(sql.Named("after", tc.after)).
						WillDelayFor(time.Minute).WillReturnRows(appHistory(900, backupNowUTC))
					started := time.Now()
					assert.Empty(t, timesWithoutBackup(t, c))
					assert.Equal(t, c.Timeout.Duration(), time.Since(started))
				}
				slow()
				for range 3 { // The mock accepts no query during the pause.
					time.Sleep(backupHistoryRetryDelay/3 - time.Second)
					assert.Empty(t, timesWithoutBackup(t, c))
				}
				time.Sleep(3 * time.Second)
				slow()
				assert.Equal(t, 2, strings.Count(log.String(),
					"backup history query took longer than 5s, next attempt in 1h0m0s: "+
						"backup history query failed: "+sqlmock.ErrCancelled.Error()), log.String())

				c.forgetOtherServer(serverStart)
				expectBackups(m, 0, appHistory(900, backupNowUTC.Add(-3*time.Hour)))
				assert.Equal(t, 3*time.Hour, timesWithoutBackup(t, c)["app full"], "a different server has no backoff")
			})
		})
	}
}

// Without the right the history is not read, because SQL Server would record an error in every cycle.
func TestCollector_BackupHistoryNeedsRights(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		c, m := mockCollector(t)
		c.Logger = logger.NewWithWriter(&log)
		for _, history := range []int{0, 1, 0, 0, 1} {
			if history == 0 {
				expectBackupAccess(m, 0)
				assert.Empty(t, timesWithoutBackup(t, c))
				continue
			}
			expectBackups(m, 0, appHistory(50, backupNowUTC.Add(-time.Hour)))
			assert.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"], "no restart or pause after a grant")
		}
		assert.Equal(t, 1, strings.Count(log.String(), "no SELECT permission on msdb.dbo.backupset"), log.String())

		// A slow check says nothing about the size of the history.
		m.ExpectQuery(queryBackupAccess).WillDelayFor(time.Minute).
			WillReturnRows(sqlmock.NewRows([]string{"history"}).AddRow(1))
		assert.Empty(t, timesWithoutBackup(t, c))
		expectBackups(m, 0, appHistory(50, backupNowUTC.Add(-time.Hour)))
		assert.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"])
	})
}

func TestCollector_BackupHistoryFailureOmitsMeasurements(t *testing.T) {
	c, m := mockCollector(t)
	expectBackupAccess(m, 1)
	m.ExpectQuery(queryBackups).WillReturnError(errors.New("permission denied"))
	assert.Empty(t, timesWithoutBackup(t, c))
	expectBackups(m, 0, appHistory(900, backupNowUTC).
		AddRow(6, "other", "B", appCreated, true, backupNowLocal, backupNowUTC, 900, nil, "unreadable", nil))
	assert.Empty(t, timesWithoutBackup(t, c))
	expectBackups(m, 0, appHistory(901, backupNowUTC.Add(-time.Hour)))
	assert.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"])
}

func TestCollector_BackupChartsGapForOnlineDatabases(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 0)
	engine := collecttest.NewChartEngine(t, c)
	for i, mode := range []string{"locked", "open", "closed", "closed", "open", "locked", "open"} {
		expectRequired(m)
		expectLoad(m)
		expectTempdb(m)
		var want []int64
		if mode == "locked" {
			expectBackupAccess(m, 1)
			m.ExpectQuery(queryBackups).WillReturnError(errors.New("history locked"))
		} else {
			now := backupNowUTC.Add(time.Duration(i) * time.Second)
			rows := backupRows().AddRow(6, "other", "B", appCreated, false, backupNowLocal, now, 7,
				backupNowUTC.Add(-time.Minute), nil, nil)
			want = append(want, 60+int64(i))
			if mode == "open" {
				rows.AddRow(5, "AppDB", "A", appCreated, false, backupNowLocal, now, 7,
					backupNowUTC.Add(-time.Hour), nil, nil)
				want = append(want, 3600+int64(i))
			}
			expectBackups(m, 0, rows)
		}
		expectJobInventory(m).WillReturnRows(jobRows())
		expectReplication(m)
		expectLocks(m)
		plan := collecttest.CollectPlan(t, c, engine)
		var got []int64
		var gaps []string
		for _, action := range plan.Actions {
			update, ok := action.(chartengine.UpdateChartAction)
			if !ok || !strings.Contains(update.ChartID, "database_time_without_backup") {
				continue
			}
			require.Len(t, update.Values, 1)
			full := update.Values[0]
			assert.Equal(t, "full", full.Name)
			if full.IsEmpty {
				gaps = append(gaps, update.ChartID)
				continue
			}
			got = append(got, full.Int64)
		}
		if i > 0 && mode != "open" {
			want := []string{"mssql_database_time_without_backup_AppDB"}
			if mode == "locked" { // "other" has no status row, so this is its first miss.
				want = append(want, "mssql_database_time_without_backup_other")
			}
			require.ElementsMatch(t, want, gaps)
		} else {
			require.Empty(t, gaps)
		}
		assert.ElementsMatch(t, want, got, "backup updates at sample %d (%s)", i, mode)
	}
}

func TestCollector_BackupSupport(t *testing.T) {
	c, m := mockCollector(t)
	expectBackups(m, 0, appHistory(900, backupNowUTC.Add(-time.Hour)))
	c.refreshServerInfo("10.50.6000", 3)
	assert.Empty(t, timesWithoutBackup(t, c))
	c.refreshServerInfo("16.0", 8) // Azure SQL Managed Instance
	assert.Empty(t, timesWithoutBackup(t, c))
	c.refreshServerInfo("11.0", 3)
	assert.Equal(t, time.Hour, timesWithoutBackup(t, c)["app full"])
}

const (
	fullAge = "SET 'full' = 3600\n"
	fullGap = "SET 'full' = \n"
)

type backupPoll struct {
	online                                          []string
	offline                                         []string
	measured                                        []string
	failure                                         error
	slow                                            bool // the query takes longer than the timeout
	backoff, restart, reject, allAges, statusFailed bool
}

// Exercise the session, database status and backup reads, including their separate
// lifetimes across restarts. A rejected plan still follows a successful store commit.
func backupSamples(t *testing.T, limit int) func(backupPoll) map[string]string {
	t.Helper()
	c, m := mockCollector(t)
	e, err := chartengine.New(chartengine.WithEnginePolicy(chartengine.EnginePolicy{MaxOutputSeriesPerContext: &limit}))
	require.NoError(t, err)
	require.NoError(t, e.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	start := serverStart
	return func(p backupPoll) map[string]string {
		t.Helper()
		if p.restart {
			start = start.Add(time.Hour)
		}
		m.ExpectQuery(querySessions).WillReturnRows(sessionRows().AddRow(start, 15, 26, "16.0", 3))
		if p.statusFailed {
			m.ExpectQuery(queryDatabaseStatus).WillReturnError(errors.New("status unavailable"))
		} else {
			status := databaseStatusRows()
			for i, name := range p.online {
				status.AddRow(5+i, name, 0, false)
			}
			for i, name := range p.offline {
				status.AddRow(5+len(p.online)+i, name, 6, false)
			}
			m.ExpectQuery(queryDatabaseStatus).WillReturnRows(status)
			switch {
			case p.backoff: // No backup query during the retry delay.
			case p.failure != nil:
				expectBackupAccess(m, 1)
				m.ExpectQuery(queryBackups).WillReturnError(p.failure)
			case p.slow:
				expectBackupAccess(m, 1)
				m.ExpectQuery(queryBackups).WillDelayFor(time.Minute).WillReturnRows(backupRows())
			default:
				c.backups.retryAt = time.Time{}
				rows := backupRows()
				for _, name := range p.measured {
					id := 5
					if name == "peer" {
						id = 6
					}
					var diff any
					if p.allAges {
						diff = backupNowUTC.Add(-time.Minute)
					}
					rows.AddRow(id, name, name, appCreated, p.allAges, backupNowLocal, backupNowUTC, 7, backupNowUTC.Add(-time.Hour), diff, nil)
				}
				expectBackups(m, 0, rows)
			}
		}
		err := runCycle(t, c, t.Context(), func(ctx context.Context) error {
			if err := c.collectSessions(ctx); err != nil {
				return err
			}
			if _, err := c.collectDatabaseStatus(ctx); err != nil {
				return err
			}
			c.collectBackups(ctx)
			return nil
		})
		require.NoError(t, m.ExpectationsWereMet())
		if p.statusFailed {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		if p.slow {
			require.True(t, c.backups.retryAt.After(time.Now().Add(59*time.Minute)))
		}
		reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
		plan, err := e.PreparePlan(reader)
		require.NoError(t, err)
		defer plan.Abort()
		frames := chartSamples(t, plan.Plan(), 1700000000+10*int64(reader.CollectMeta().LastSuccessSeq))
		if !p.reject {
			require.NoError(t, plan.Commit())
		}
		if p.statusFailed {
			require.Empty(t, frames)
		}
		got := map[string]string{}
		for id, body := range frames {
			if name, ok := strings.CutPrefix(id, "database_time_without_backup_"); ok {
				got[name] = body
			}
		}
		return got
	}
}

func TestCollector_BackupExclusions(t *testing.T) {
	poll := backupSamples(t, 0)
	both := []string{"app", "peer"}
	available := backupPoll{online: both, measured: both}
	excluded := backupPoll{online: both, measured: []string{"peer"}}
	failed := backupPoll{online: both, failure: errors.New("locked")}
	require.Empty(t, poll(failed))
	require.Equal(t, map[string]string{"app": fullAge, "peer": fullAge}, poll(available))
	// A database joining an availability group remains online but leaves the backup query.
	for i := range 100 {
		want := map[string]string{"peer": fullAge}
		if i < 2 {
			want["app"] = fullGap
		}
		require.Equal(t, want, poll(excluded), "miss %d", i+1)
	}
	require.Equal(t, map[string]string{"peer": fullGap}, poll(failed))
	require.Equal(t, fullAge, poll(available)["app"])
	require.Equal(t, fullGap, poll(excluded)["app"])
	require.Equal(t, fullAge, poll(available)["app"])
	// An online row during a query outage resets consecutive absences.
	for _, p := range []backupPoll{excluded, excluded, failed, excluded, excluded} {
		require.Equal(t, fullGap, poll(p)["app"])
	}
	require.Empty(t, poll(backupPoll{statusFailed: true}))
	require.NotContains(t, poll(excluded), "app")
}

func TestCollector_BackupAbsence(t *testing.T) {
	app := []string{"app"}
	failed := errors.New("locked")
	for name, p := range map[string]backupPoll{
		"hidden from both reads": {},
		"hidden during outage":   {failure: failed},
		"offline during outage":  {offline: app, failure: failed},
		"offline":                {offline: app},
	} {
		t.Run(name, func(t *testing.T) {
			poll := backupSamples(t, 0)
			available := backupPoll{online: app, measured: app}
			require.Equal(t, fullAge, poll(available)["app"])
			require.Equal(t, fullGap, poll(p)["app"])
			require.Empty(t, poll(backupPoll{statusFailed: true}))
			require.Equal(t, fullGap, poll(p)["app"])
			require.Empty(t, poll(p))
			require.Equal(t, fullAge, poll(available)["app"])
		})
	}
}

func TestCollector_BackupBackoffAndRejectedPlan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		poll := backupSamples(t, 0)
		both := []string{"app", "peer"}
		require.Equal(t, fullAge, poll(backupPoll{online: both, measured: both, reject: true})["app"])
		require.Equal(t, map[string]string{"app": fullGap, "peer": fullGap}, poll(backupPoll{online: both, slow: true}))
		app := []string{"app"}
		for i := range 359 {
			want := map[string]string{"app": fullGap}
			if i < 2 {
				want["peer"] = fullGap
			}
			require.Equal(t, want, poll(backupPoll{online: app, backoff: true}), "retry poll %d", i+1)
		}
		require.Equal(t, map[string]string{"app": fullAge}, poll(backupPoll{online: app, measured: app}))
	})
}

func TestCollector_BackupDimensionsAcrossRestart(t *testing.T) {
	poll := backupSamples(t, 0)
	app := []string{"app"}
	unavailable := "SET 'differential' = \nSET 'log' = \n"
	failed := errors.New("locked")
	require.Equal(t, fullAge+"SET 'differential' = 60\nSET 'log' = 864000\n", poll(backupPoll{online: app, measured: app, allAges: true})["app"])
	require.Equal(t, fullGap+unavailable, poll(backupPoll{online: app, restart: true, failure: failed})["app"])
	require.Equal(t, fullAge+unavailable, poll(backupPoll{online: app, measured: app})["app"])
	require.Equal(t, fullGap+unavailable, poll(backupPoll{online: app, failure: failed})["app"])
}

func TestCollector_BackupLabelIdentity(t *testing.T) {
	poll := backupSamples(t, 0)
	require.Equal(t, fullAge, poll(backupPoll{online: []string{"app"}, measured: []string{" app "}})["app"])
	for _, name := range []string{"app", "app", "app", " app ", " app ", " app "} {
		require.Equal(t, map[string]string{"app": fullGap}, poll(backupPoll{online: []string{name}, failure: errors.New("locked")}))
	}
	renamed := []string{"renamed"}
	require.Equal(t, map[string]string{"app": fullGap, "renamed": fullAge}, poll(backupPoll{online: renamed, measured: renamed}))
}
